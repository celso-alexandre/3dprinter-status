package bambu

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
	"github.com/celso-alexandre/3dprinter-status/internal/mqtt"
)

const testSerial = "0300TEST0000001"

func newCertificate(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: testSerial}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pinOf(leaf)
}

func serve(t *testing.T, config *tls.Config, handle func(net.Conn)) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { defer connection.Close(); handle(connection) }()
		}
	}()
	return listener.Addr().String()
}

func report1(fields string) []byte { return []byte(`{"print":{` + fields + `}}`) }

func broker(messages ...[]byte) func(net.Conn) {
	return func(connection net.Conn) {
		reader := bufio.NewReader(connection)
		for {
			kind, body, err := mqtt.ReadPacket(reader)
			if err != nil {
				return
			}
			switch {
			case kind == mqtt.Connect && bytes.HasSuffix(body, mqtt.Text("secret")):
				connection.Write([]byte{mqtt.ConnAck, 2, 0, 0})
			case kind == mqtt.Connect:
				connection.Write([]byte{mqtt.ConnAck, 2, 0, 5})
			case kind == mqtt.Publish && bytes.Contains(body, []byte("pushall")):
				for _, message := range messages {
					connection.Write(mqtt.Packet(mqtt.Publish, mqtt.Text("device/"+testSerial+"/report"), message))
				}
			}
		}
	}
}

func eventually(t *testing.T, what string, isTrue func() bool) {
	t.Helper()
	for range 200 {
		if isTrue() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("never happened: " + what)
}

func TestReadsTheStatusOverTheNetwork(t *testing.T) {
	certificate, pin := newCertificate(t)
	padding := strings.Repeat("x", 20000)
	address := serve(t, &tls.Config{Certificates: []tls.Certificate{certificate}}, broker(
		report1(`"gcode_state":"RUNNING","mc_percent":40,"mc_remaining_time":"25","layer_num":7,"total_layer_num":100,"subtask_name":"cube","subtask_id":"9","other":"`+padding+`"`),
		report1(`"mc_percent":41`)))
	saved := make(chan Job, 9)
	client := New(Printer{Serial: testSerial, Name: "Mini", Code: "secret", Pin: pin}, Job{}, func(job Job) { saved <- job })
	if got := client.Status().State; got != anycubic.Offline {
		t.Fatalf("before the first message: %s", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go client.listen(ctx, address)
	eventually(t, "41%", func() bool { return client.Status().Percent == 41 })
	got := client.Status()
	if got.State != anycubic.Printing || got.File != "cube" || got.MinutesLeft != 25 || got.Layer != 7 || got.Layers != 100 || got.JobID == 0 || got.Brand != Brand {
		t.Fatalf("got %+v", got)
	}
	if job := <-saved; job.ID != got.JobID {
		t.Fatalf("saved %+v", job)
	}
}

func TestRefusesAWrongCodeAndAnotherDevice(t *testing.T) {
	certificate, pin := newCertificate(t)
	address := serve(t, &tls.Config{Certificates: []tls.Certificate{certificate}}, broker())
	if _, err := logIn(t.Context(), address, testSerial, pin, "wrong"); !errors.Is(err, ErrCode) {
		t.Errorf("wrong code: %v", err)
	}
	_, otherPin := newCertificate(t)
	if _, err := logIn(t.Context(), address, testSerial, otherPin, "secret"); !errors.Is(err, ErrIdentity) {
		t.Errorf("another key: %v", err)
	}
	opened, err := logIn(t.Context(), address, "", "", "secret")
	if err != nil || opened.serial != testSerial || opened.pin != pin {
		t.Errorf("first time: %+v, %v", opened, err)
	}
	if _, err := logIn(t.Context(), "127.0.0.1:1", "", "", "secret"); !errors.Is(err, ErrSilent) {
		t.Errorf("nobody there: %v", err)
	}
}

func TestStatesAndOutcomes(t *testing.T) {
	for _, test := range []struct {
		fields  string
		state   anycubic.State
		outcome anycubic.Outcome
		reason  string
	}{
		{`"gcode_state":"IDLE"`, anycubic.Idle, "", ""},
		{`"gcode_state":"PREPARE","stg_cur":2`, anycubic.Preparing, "", ""},
		{`"gcode_state":"RUNNING","layer_num":0`, anycubic.Preparing, "", ""},
		{`"gcode_state":"RUNNING","layer_num":3`, anycubic.Printing, "", ""},
		{`"gcode_state":"PAUSE"`, anycubic.Paused, "", ""},
		{`"gcode_state":"PAUSE","print_error":117473297`, anycubic.Error, "", "0700-8011"},
		{`"gcode_state":"FINISH"`, anycubic.Idle, anycubic.Finished, ""},
		{`"gcode_state":"FAILED","print_error":50348044`, anycubic.Idle, anycubic.Stopped, ""},
		{`"gcode_state":"FAILED","print_error":117473297`, anycubic.Idle, anycubic.Failed, "0700-8011"},
		{`"gcode_state":"NEW"`, anycubic.Unclear, "", ""},
	} {
		client := New(Printer{Serial: testSerial}, Job{}, func(Job) {})
		client.hear(report1(test.fields), time.Now())
		if got := client.Status(); got.State != test.state || got.Outcome != test.outcome || got.Reason != test.reason {
			t.Errorf("%s: got %s %q %q", test.fields, got.State, got.Outcome, got.Reason)
		}
	}
}

func TestEachPrintGetsItsOwnNumber(t *testing.T) {
	client := New(Printer{Serial: testSerial}, Job{}, func(Job) {})
	start := time.Now()
	hear := func(after time.Duration, fields string) int64 {
		client.hear(report1(fields), start.Add(after))
		return client.Status().JobID
	}
	first := hear(0, `"gcode_state":"PREPARE","subtask_name":"old","subtask_id":"0"`)
	if hear(5*time.Second, `"subtask_name":"cube"`) != first || hear(time.Hour, `"gcode_state":"RUNNING"`) != first || hear(2*time.Hour, `"gcode_state":"FAILED","print_error":50348044`) != first {
		t.Fatal("one print became two")
	}
	if hear(2*time.Hour, `"print_error":0`); client.Status().Outcome != anycubic.Stopped {
		t.Fatal("a cancelled print became a failed one when its message was closed")
	}
	again := New(Printer{Serial: testSerial}, client.job, func(Job) {})
	again.hear(report1(`"gcode_state":"FAILED","subtask_name":"cube","subtask_id":"0"`), start.Add(3*time.Hour))
	if got := again.Status(); got.JobID != first || got.Outcome != anycubic.Stopped {
		t.Fatalf("after a restart: %+v", got)
	}
	if second := hear(4*time.Hour, `"gcode_state":"PREPARE"`); second <= first {
		t.Fatal("the same file printed again is a new print")
	}
}

func TestCameraIsSharedAndStops(t *testing.T) {
	certificate, pin := newCertificate(t)
	var mutex sync.Mutex
	opened, closed := 0, 0
	picture := []byte{0xFF, 0xD8, 1, 2, 3, 0xFF, 0xD9}
	address := serve(t, &tls.Config{Certificates: []tls.Certificate{certificate}}, func(connection net.Conn) {
		hello := make([]byte, 80)
		if _, err := io.ReadFull(connection, hello); err != nil || !bytes.Equal(hello, signInPacket("secret")) {
			return
		}
		mutex.Lock()
		opened++
		mutex.Unlock()
		for {
			header := make([]byte, 16)
			binary.LittleEndian.PutUint32(header, uint32(len(picture)))
			if _, err := connection.Write(append(header, picture...)); err != nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		mutex.Lock()
		closed++
		mutex.Unlock()
	})
	client := New(Printer{Serial: testSerial, Code: "secret", Pin: pin}, Job{}, func(Job) {})
	one, leaveOne := client.camera.watch(address)
	two, leaveTwo := client.camera.watch(address)
	for _, viewer := range []<-chan []byte{one, two, one, two} {
		if got := <-viewer; !bytes.Equal(got, picture) {
			t.Fatalf("got %v", got)
		}
	}
	leaveOne()
	leaveOne()
	if got := <-two; !bytes.Equal(got, picture) {
		t.Fatal("the second viewer lost the picture")
	}
	leaveTwo()
	eventually(t, "camera closed", func() bool { mutex.Lock(); defer mutex.Unlock(); return opened == 1 && closed == 1 })
	gone, leave := client.camera.watch("127.0.0.1:1")
	defer leave()
	if _, isLive := <-gone; isLive {
		t.Fatal("a picture came from nowhere")
	}
}

type card struct {
	mutex   sync.Mutex
	folders map[string][]string
	deleted []string
}

func (c *card) serve(config *tls.Config) func(net.Conn) {
	return func(connection net.Conn) {
		say := func(line string) { fmt.Fprintf(connection, "%s\r\n", line) }
		say("220 ready")
		var data net.Listener
		lines := bufio.NewScanner(connection)
		for lines.Scan() {
			command, value, _ := strings.Cut(lines.Text(), " ")
			switch command {
			case "USER":
				say("331 password")
			case "PASS":
				if value != "secret" {
					say("530 no")
					return
				}
				say("230 in")
			case "PBSZ", "PROT", "TYPE":
				say("200 ok")
			case "PASV":
				data, _ = net.Listen("tcp", "127.0.0.1:0")
				port := data.Addr().(*net.TCPAddr).Port
				say(fmt.Sprintf("227 Entering Passive Mode (10,9,8,7,%d,%d).", port>>8, port&255))
			case "LIST":
				plain, err := data.Accept()
				data.Close()
				if err != nil {
					return
				}
				say("150 here")
				secure := tls.Server(plain, config)
				if secure.Handshake(); !secure.ConnectionState().DidResume {
					say("522 session not continued")
					secure.Close()
					continue
				}
				c.mutex.Lock()
				fmt.Fprint(secure, strings.Join(c.folders[value], "\r\n"), "\r\n")
				c.mutex.Unlock()
				secure.Close()
				say("226 done")
			case "DELE":
				c.mutex.Lock()
				c.deleted = append(c.deleted, value)
				c.mutex.Unlock()
				say("250 gone")
			}
		}
	}
}

func TestListsAndDeletesFiles(t *testing.T) {
	certificate, pin := newCertificate(t)
	config := &tls.Config{Certificates: []tls.Certificate{certificate}, MaxVersion: tls.VersionTLS12}
	config.SetSessionTicketKeys([][32]byte{{1}})
	memory := &card{folders: map[string][]string{
		"/": {"drwxr-xr-x    2 root     root         4096 Jan 01 00:00 cache", "drwxr-xr-x    2 root     root         4096 Jan 01  2026 timelapse",
			"-rw-r--r--    1 root     root      1000000 Jan 01 00:00 cube  two.gcode.3mf", "-rw-r--r--    1 root     root           10 Jan 01 00:00 settings.bin", "total 5"},
		"/cache":     {"-rw-r--r--    1 root     root      2000000 Jan 01 00:00 vaso ç.3mf"},
		"/timelapse": {"-rw-r--r--    1 root     root      3000000 Jan 01 00:00 video.mp4"},
	}}
	address := serve(t, config, memory.serve(config))
	client := New(Printer{Serial: testSerial, Code: "secret", Pin: pin}, Job{}, func(Job) {})
	files, err := client.filesAt(t.Context(), address)
	want := []anycubic.File{{Path: "/cache/vaso ç.3mf", Size: 2000000, Kind: anycubic.Model}, {Path: "/timelapse/video.mp4", Size: 3000000, Kind: anycubic.Video}, {Path: "/cube  two.gcode.3mf", Size: 1000000, Kind: anycubic.Model}, {Path: "/settings.bin", Size: 10, Kind: anycubic.Other}}
	if err != nil || !slices.Equal(files, want) {
		t.Fatalf("got %+v, %v", files, err)
	}
	chosen := []string{"/cube  two.gcode.3mf", "/cache/vaso ç.3mf"}
	for _, state := range []string{"", "RUNNING", "PAUSE", "PREPARE"} {
		client.hear(report1(`"gcode_state":"`+state+`"`), time.Now())
		if count, err := client.deleteAt(t.Context(), address, chosen); !errors.Is(err, ErrPrinting) || count != 0 {
			t.Errorf("%q: %d, %v", state, count, err)
		}
	}
	client.hear(report1(`"gcode_state":"FINISH"`), time.Now())
	for _, bad := range []string{"/settings.bin", "/cache", "/other.3mf", "/cube  two.gcode.3mf\r\nDELE /settings.bin", "/cache/../cube  two.gcode.3mf"} {
		if _, err := client.deleteAt(t.Context(), address, []string{chosen[0], bad}); !errors.Is(err, ErrNoFile) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if len(memory.deleted) != 0 {
		t.Fatalf("deleted %v", memory.deleted)
	}
	if count, err := client.deleteAt(t.Context(), address, chosen); err != nil || count != 2 || !slices.Equal(memory.deleted, chosen) {
		t.Fatalf("got %d, %v, %v", count, err, memory.deleted)
	}
	client.printer.Code = "wrong"
	if _, err := client.filesAt(t.Context(), address); !errors.Is(err, ErrCode) {
		t.Errorf("wrong code: %v", err)
	}
}
