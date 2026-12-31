package anycubic

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/mqtt"
)

type authority struct {
	key         *rsa.PrivateKey
	certificate *x509.Certificate
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newAuthority(t *testing.T) authority {
	t.Helper()
	key := newKey(t)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test CA"}, NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return authority{key, certificate}
}

func (a authority) issue(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key := newKey(t)
	template := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, a.certificate, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func channelFile(t *testing.T, a authority) string {
	t.Helper()
	client := a.issue(t, "client")
	content := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.certificate.Raw})
	content = append(content, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: client.Certificate[0]})...)
	content = append(content, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(client.PrivateKey.(*rsa.PrivateKey))})...)
	path := filepath.Join(t.TempDir(), "channel.pem")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// fakeCloud is the cloud, its message channel and one printer with files.
type fakeCloud struct {
	mutex      sync.Mutex
	files      []string
	deleted    []string
	isPrinting int
	dropAfter  int
	refuse     bool
	viewer     net.Conn
	logins     int
}

func (f *fakeCloud) channel(connection net.Conn) {
	reader := bufio.NewReader(connection)
	for {
		kind, body, err := mqtt.ReadPacket(reader)
		if err != nil {
			return
		}
		f.mutex.Lock()
		switch kind {
		case mqtt.Connect:
			f.viewer = connection
			f.logins++
			if strings.Contains(string(body), "user|pcf|me@example.com|") {
				connection.Write([]byte{mqtt.ConnAck, 2, 0, 0})
			} else {
				connection.Write([]byte{mqtt.ConnAck, 2, 0, 5})
			}
		case mqtt.Subscribe:
			connection.Write([]byte{mqtt.SubAck, 3, 0, 1, 0})
		}
		f.mutex.Unlock()
	}
}

func (f *fakeCloud) say(action, state string, data any) {
	content, _ := json.Marshal(map[string]any{"action": action, "state": state, "code": 200, "data": data})
	f.viewer.Write(mqtt.Packet(mqtt.Publish, mqtt.Text("anycubic/anycubicCloud/v1/printer/public/20030/thekey/response"), []byte(`{"action":"","state":"","data":null}`)))
	f.viewer.Write(mqtt.Packet(mqtt.Publish, mqtt.Text("anycubic/anycubicCloud/v1/printer/public/20030/thekey/file/report"), content))
}

func (f *fakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	data := `{}`
	switch {
	case strings.HasSuffix(r.URL.Path, pathUser):
		data = `{"user_email":"me@example.com"}`
	case strings.HasSuffix(r.URL.Path, pathPrinters):
		data = fmt.Sprintf(`[{"id":7,"key":"thekey","name":"X","machine_type":20030,"device_status":1,"is_printing":%d},{"id":8,"key":"off","name":"Y","machine_type":20030,"device_status":2,"is_printing":1}]`, max(1, f.isPrinting))
	case strings.HasSuffix(r.URL.Path, pathJobs):
		data = `[]`
	case strings.HasSuffix(r.URL.Path, pathOrder):
		var order struct {
			ID   int `json:"order_id"`
			Data struct {
				Name string `json:"filename"`
				Path string `json:"path"`
			} `json:"data"`
		}
		json.NewDecoder(r.Body).Decode(&order)
		switch order.ID {
		case orderListFiles:
			records := []map[string]any{{"filename": "test_model", "is_dir": true, "size": 0}}
			for _, name := range f.files {
				records = append(records, map[string]any{"filename": name, "is_dir": false, "size": 10})
			}
			f.say("listLocal", "done", map[string]any{"records": records})
		case orderDeleteFile:
			if f.refuse {
				f.say("deleteLocal", "failed", nil)
				break
			}
			f.files = slices.DeleteFunc(f.files, func(name string) bool { return name == order.Data.Name })
			f.deleted = append(f.deleted, order.Data.Name)
			if f.dropAfter > 0 && len(f.deleted)%f.dropAfter == 0 {
				f.viewer.Close()
			} else {
				f.say("deleteLocal", "success", nil)
			}
		}
	}
	fmt.Fprintf(w, `{"code":1,"data":%s}`, data)
}

func newFiles(t *testing.T, cloud *fakeCloud, server tls.Certificate, trusted authority) *Client {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{server}, ClientAuth: tls.RequireAnyClientCert})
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
			go func() { defer connection.Close(); cloud.channel(connection) }()
		}
	}()
	web := httptest.NewServer(cloud)
	t.Cleanup(web.Close)
	channel, err := LoadChannel(channelFile(t, trusted))
	if err != nil {
		t.Fatal(err)
	}
	channel.address = listener.Addr().String()
	client := New(Session{Token: "token"}, func(Session) error { return nil })
	client.base = web.URL
	client.UseChannel(channel)
	return client
}

func TestListsAndDeletesFilesThroughTheCloud(t *testing.T) {
	trusted := newAuthority(t)
	server := trusted.issue(t, "*.anycubic.com")
	cloud := &fakeCloud{files: []string{"a.gcode", "b c.gcode", "d.3mf", "e.gcode", "notes.txt"}}
	client := newFiles(t, cloud, server, trusted)
	files, err := client.Files(t.Context(), 7)
	if err != nil || len(files) != 5 || files[1] != (File{Path: "/b c.gcode", Size: 10, Kind: Model}) || files[4].Kind != Other {
		t.Fatalf("got %+v, %v", files, err)
	}
	if _, err := client.Files(t.Context(), 8); !errors.Is(err, ErrOff) {
		t.Errorf("printer that is off: %v", err)
	}
	if _, err := client.Files(t.Context(), 9); !errors.Is(err, ErrNoPrinter) {
		t.Errorf("unknown printer: %v", err)
	}
	for _, bad := range []string{"/notes.txt", "/test_model", "/other.gcode", "a.gcode"} {
		if count, err := client.DeleteFiles(t.Context(), 7, []string{"/a.gcode", bad}); !errors.Is(err, ErrNoFile) || count != 0 {
			t.Errorf("%s: %d, %v", bad, count, err)
		}
	}
	cloud.isPrinting = printerBusy
	if count, err := client.DeleteFiles(t.Context(), 7, []string{"/a.gcode"}); !errors.Is(err, ErrNotFree) || count != 0 {
		t.Errorf("busy: %d, %v", count, err)
	}
	cloud.isPrinting, cloud.refuse = 0, true
	if count, err := client.DeleteFiles(t.Context(), 7, []string{"/a.gcode"}); !errors.Is(err, errNotGone) || count != 0 {
		t.Errorf("refused: %d, %v", count, err)
	}
	cloud.refuse = false
	if len(cloud.deleted) != 0 {
		t.Fatalf("deleted %v", cloud.deleted)
	}
	cloud.dropAfter = 2
	wanted := []string{"/a.gcode", "/b c.gcode", "/d.3mf", "/e.gcode"}
	before := cloud.logins
	if count, err := client.DeleteFiles(t.Context(), 7, wanted); err != nil || count != 4 || len(cloud.deleted) != 4 || !slices.Equal(cloud.files, []string{"notes.txt"}) {
		t.Fatalf("got %d, %v, deleted %v, left %v", count, err, cloud.deleted, cloud.files)
	}
	if cloud.logins-before < 2 {
		t.Fatal("the connection was never lost")
	}
}

func TestChannelRefusesAnotherServer(t *testing.T) {
	trusted, other := newAuthority(t), newAuthority(t)
	for name, server := range map[string]tls.Certificate{"another authority": other.issue(t, "*.anycubic.com"), "another name": trusted.issue(t, "evil.example")} {
		cloud := &fakeCloud{}
		if _, err := newFiles(t, cloud, server, trusted).Files(t.Context(), 7); err == nil || cloud.logins != 0 {
			t.Errorf("%s: %v, %d sign-ins", name, err, cloud.logins)
		}
	}
	if _, err := LoadChannel(filepath.Join(t.TempDir(), "none")); !errors.Is(err, ErrNoChannel) {
		t.Errorf("no file: %v", err)
	}
	if _, err := New(Session{Token: "x"}, nil).Files(t.Context(), 7); !errors.Is(err, ErrNoChannel) {
		t.Errorf("no channel: %v", err)
	}
}
