package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/pion/webrtc/v4"
)

var (
	fakeSPS = []byte{0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc9, 0x20}
	fakePPS = []byte{0x68, 0xcb, 0x83, 0xcb, 0x20}
)

type fakeCamera struct {
	server *gortsplib.Server
	stream *gortsplib.ServerStream
	played chan struct{}
	closed chan struct{}
}

func (f *fakeCamera) open(connection *gortsplib.ServerConn, request *base.Request, path string) (*base.Response, *gortsplib.ServerStream, error) {
	if !connection.VerifyCredentials(request, "admin", "s3cret") {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	if strings.Trim(path, "/") != "one" {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, f.stream, nil
}

func (f *fakeCamera) OnDescribe(c *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return f.open(c.Conn, c.Request, c.Path)
}

func (f *fakeCamera) OnSetup(c *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	return f.open(c.Conn, c.Request, c.Path)
}

func (f *fakeCamera) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	f.played <- struct{}{}
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (f *fakeCamera) OnSessionClose(*gortsplib.ServerHandlerOnSessionCloseCtx) {
	select {
	case f.closed <- struct{}{}:
	default:
	}
}

func startFakeCamera(t *testing.T, video format.Format) (*fakeCamera, string) {
	t.Helper()
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	probe.Close()
	fake := &fakeCamera{played: make(chan struct{}, 9), closed: make(chan struct{}, 9)}
	fake.server = &gortsplib.Server{Handler: fake, RTSPAddress: address}
	if err := fake.server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.server.Close)
	media := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{video}}
	fake.stream = &gortsplib.ServerStream{Server: fake.server, Desc: &description.Session{Medias: []*description.Media{media}}}
	if err := fake.stream.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.stream.Close)
	if h264, isH264 := video.(*format.H264); isH264 {
		encoder, err := h264.CreateEncoder()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		t.Cleanup(func() { cancel(); <-stopped })
		go func() {
			defer close(stopped)
			for count := uint32(0); ctx.Err() == nil; count++ {
				unit := append([]byte{0x41}, bytes.Repeat([]byte{7}, 3000)...)
				if count%10 == 0 {
					unit[0] = 0x65
				}
				packets, _ := encoder.Encode([][]byte{unit})
				for _, packet := range packets {
					packet.Timestamp = count * usualStep
					fake.stream.WritePacketRTP(media, packet)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	return fake, address
}

func newTestLive(t *testing.T) *live {
	t.Helper()
	service, err := newLive("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func newTestList(t *testing.T, folder string) *cameraList {
	t.Helper()
	past, err := openHistory(filepath.Join(folder, "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { past.db.Close() })
	secret, err := openKey(filepath.Join(folder, "key"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := openCameraList(past.db, secret)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func newCameraServer(t *testing.T, all ...camera) *server {
	t.Helper()
	list := newTestList(t, t.TempDir())
	list.all = all
	return &server{source: &fakeSource{signedIn: true}, state: "mine", cameras: list, live: newTestLive(t), watchers: []netip.Addr{netip.MustParseAddr("192.0.2.20")}}
}

func newOffer(t *testing.T) (*webrtc.PeerConnection, string) {
	t.Helper()
	settings := webrtc.SettingEngine{}
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	peer, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	if _, err := peer.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	offer, err := peer.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	return peer, offer.SDP
}

func TestCameraVideoReachesTwoViewersThroughOneConnection(t *testing.T) {
	fake, address := startFakeCamera(t, &format.H264{PayloadTyp: 96, SPS: fakeSPS, PPS: fakePPS, PacketizationMode: 1})
	service := newCameraServer(t, camera{ID: "a", Name: "Bench", Address: "rtsp://admin:s3cret@" + address + "/one"})
	service.live.warm = 50 * time.Millisecond
	var peers []*webrtc.PeerConnection
	for range 2 {
		peer, offer := newOffer(t)
		peers = append(peers, peer)
		first := make(chan []byte, 1)
		seen := make(chan struct{})
		peer.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
			for count := 0; ; count++ {
				packet, _, err := track.ReadRTP()
				if err != nil {
					return
				}
				if count == 0 {
					first <- packet.Payload
				}
				if count == 100 {
					close(seen)
				}
			}
		})
		body, _ := json.Marshal(map[string]string{"offer": offer})
		answer := ask(service, "POST", "/api/cameras/a/watch", string(body), nil)
		var result struct{ Answer string }
		if json.Unmarshal(answer.Body.Bytes(), &result); answer.Code != http.StatusOK || result.Answer == "" {
			t.Fatalf("got %d %s", answer.Code, answer.Body)
		}
		if err := peer.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: result.Answer}); err != nil {
			t.Fatal(err)
		}
		select {
		case payload := <-first:
			if !bytes.Contains(payload, fakeSPS) || !bytes.Contains(payload, fakePPS) {
				t.Errorf("the video does not start with its parameters: % x", payload[:min(40, len(payload))])
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no video")
		}
		select {
		case <-seen:
		case <-time.After(5 * time.Second):
			t.Fatal("the video stopped")
		}
	}
	if len(fake.played) != 1 {
		t.Errorf("the camera was opened %d times", len(fake.played))
	}
	peers[0].Close()
	select {
	case <-fake.closed:
		t.Fatal("closed with someone watching")
	case <-time.After(500 * time.Millisecond):
	}
	peers[1].Close()
	select {
	case <-fake.closed:
	case <-time.After(15 * time.Second):
		t.Fatal("the camera stays open with nobody watching")
	}
}

func TestCameraProblemsAreExplained(t *testing.T) {
	_, good := startFakeCamera(t, &format.H264{PayloadTyp: 96, PacketizationMode: 1})
	_, other := startFakeCamera(t, &format.H265{PayloadTyp: 96})
	service := newCameraServer(t,
		camera{ID: "password", Address: "rtsp://admin:wr0ng@" + good + "/one"},
		camera{ID: "path", Address: "rtsp://admin:s3cret@" + good + "/two"},
		camera{ID: "h265", Address: "rtsp://admin:s3cret@" + other + "/one"},
		camera{ID: "off", Address: "rtsp://admin:s3cret@127.0.0.1:1/one"},
	)
	for id, want := range map[string]string{"password": "senha", "path": "endereço", "h265": "H.265", "off": "não respondeu", "missing": "não existe mais"} {
		_, offer := newOffer(t)
		body, _ := json.Marshal(map[string]string{"offer": offer})
		answer := ask(service, "POST", "/api/cameras/"+id+"/watch", string(body), nil)
		if answer.Code == http.StatusOK || !strings.Contains(answer.Body.String(), want) || strings.Contains(answer.Body.String(), "wr0ng") {
			t.Errorf("%s: got %d %s", id, answer.Code, answer.Body)
		}
	}
}

func TestCameraAddressStaysOnThisComputer(t *testing.T) {
	folder := t.TempDir()
	service := newCameraServer(t)
	service.cameras = newTestList(t, folder)
	answer := ask(service, "POST", "/api/cameras", `{"name":" Bench ","printer":7,"address":"rtsp://admin:s3cret@192.0.2.50/one"}`, nil)
	var saved cameraView
	if json.Unmarshal(answer.Body.Bytes(), &saved); answer.Code != http.StatusOK || saved.ID == "" || saved.Name != "Bench" || saved.Printer != 7 {
		t.Fatalf("got %d %s", answer.Code, answer.Body)
	}
	if info, err := os.Stat(filepath.Join(folder, "key")); err != nil || info.Mode().Perm() != 0o600 || info.Size() != keySize {
		t.Fatalf("got %v %v", info, err)
	}
	files, _ := filepath.Glob(filepath.Join(folder, "*"))
	for _, file := range files {
		if content, err := os.ReadFile(file); err != nil || bytes.Contains(content, []byte("s3cret")) || bytes.Contains(content, []byte("192.0.2.50")) {
			t.Errorf("%s holds the address in plain text (%v)", file, err)
		}
	}
	page := ask(service, "GET", "/api/printers", "", nil).Body.String()
	if !strings.Contains(page, `"name":"Bench"`) || !strings.Contains(page, `"manage_cameras":true`) || strings.Contains(page+answer.Body.String(), "s3cret") {
		t.Fatalf("got %s", page)
	}
	if answer := ask(service, "POST", "/api/cameras", `{"id":"`+saved.ID+`","name":"Shelf"}`, nil); answer.Code != http.StatusOK {
		t.Fatalf("got %d %s", answer.Code, answer.Body)
	}
	again := newTestList(t, folder)
	if kept, _ := again.find(saved.ID); kept.Name != "Shelf" || kept.Printer != 0 || kept.Address != "rtsp://admin:s3cret@192.0.2.50/one" {
		t.Fatalf("got %+v", kept)
	}
	for _, body := range []string{`{"name":"","address":"rtsp://a/b"}`, `{"name":"x"}`, `{"name":"x","address":"http://a/b"}`, `{"name":"x","address":"file:///etc/passwd"}`, `{"name":"x","address":"rtsp:///b"}`} {
		if answer := ask(service, "POST", "/api/cameras", body, nil); answer.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d", body, answer.Code)
		}
	}
	for range 2 {
		answer = ask(service, "DELETE", "/api/cameras/"+saved.ID, "", nil)
	}
	if answer.Code != http.StatusNotFound || len(service.cameras.views()) != 0 || len(newTestList(t, folder).all) != 0 {
		t.Fatalf("got %d", answer.Code)
	}
}

func TestOnlyTheRightPlacesUseCameras(t *testing.T) {
	service := newCameraServer(t, camera{ID: "a", Name: "Bench", Address: "rtsp://127.0.0.1:1/one"})
	body := `{"name":"x","address":"rtsp://a/b"}`
	evil := func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }
	for _, test := range []struct{ method, path string }{{"POST", "/api/cameras"}, {"DELETE", "/api/cameras/a"}, {"POST", "/api/cameras/a/watch"}} {
		if answer := ask(service, test.method, test.path, body, evil); answer.Code != http.StatusForbidden {
			t.Errorf("another site, %s %s: got %d", test.method, test.path, answer.Code)
		}
		if answer := askOn(service, true, test.method, test.path, body, nil); answer.Code == http.StatusOK || answer.Code == http.StatusBadGateway {
			t.Errorf("network, %s %s: got %d", test.method, test.path, answer.Code)
		}
	}
	allowed := func(r *http.Request) { r.RemoteAddr = "192.0.2.20:5000" }
	if page := askOn(service, true, "GET", "/api/printers", "", allowed).Body.String(); !strings.Contains(page, "Bench") || strings.Contains(page, "manage_cameras") {
		t.Errorf("allowed computer: got %s", page)
	}
	if answer := askOn(service, true, "POST", "/api/cameras/a/watch", `{"offer":"x"}`, allowed); answer.Code != http.StatusBadGateway {
		t.Errorf("allowed computer: got %d", answer.Code)
	}
	if answer := askOn(service, true, "DELETE", "/api/cameras/a", "", allowed); answer.Code == http.StatusOK || len(service.cameras.views()) != 1 {
		t.Errorf("allowed computer removed a camera: got %d", answer.Code)
	}
	if page := askOn(service, true, "GET", "/api/printers", "", nil).Body.String(); strings.Contains(page, "Bench") {
		t.Errorf("network: got %s", page)
	}
}

func TestSlowViewerSkipsToTheNextKeyFrame(t *testing.T) {
	slow := &viewer{frames: make(chan frame, 2)}
	for at, isKey := range []bool{true, false, false, false} {
		slow.offer(frame{time: uint32(at), isKey: isKey})
	}
	<-slow.frames
	slow.offer(frame{time: 4})
	slow.offer(frame{time: 5, isKey: true})
	<-slow.frames
	if next := <-slow.frames; next.time != 5 {
		t.Fatalf("got frame %d", next.time)
	}
}

func TestPasswordIsNotLogged(t *testing.T) {
	address := "rtsp://admin:p%40ss@192.0.2.50/one"
	for _, text := range []string{"cannot open " + address, "user admin:p%40ss@192.0.2.50", "wrong password p@ss"} {
		if got := hidePassword(errors.New(text), address); strings.Contains(got, "p%40ss") || strings.Contains(got, "p@ss") {
			t.Errorf("got %s", got)
		}
	}
}

func TestAnotherKeyAsksForTheAddressAgain(t *testing.T) {
	folder := t.TempDir()
	saved, err := newTestList(t, folder).put(camera{Name: "Bench", Address: "rtsp://192.0.2.50/one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(folder, "key")); err != nil {
		t.Fatal(err)
	}
	service := newCameraServer(t)
	service.cameras = newTestList(t, folder)
	if answer := ask(service, "POST", "/api/cameras/"+saved.ID+"/watch", `{"offer":"x"}`, nil); answer.Code != http.StatusConflict || !strings.Contains(answer.Body.String(), "de novo") {
		t.Fatalf("got %d %s", answer.Code, answer.Body)
	}
	if _, err := service.cameras.put(camera{ID: saved.ID, Name: "Bench"}); !errors.Is(err, errCameraAddress) {
		t.Fatalf("got %v", err)
	}
	if _, err := service.cameras.put(camera{ID: saved.ID, Name: "Bench", Address: "rtsp://192.0.2.51/one"}); err != nil {
		t.Fatal(err)
	}
	if got := newTestList(t, folder).all; len(got) != 1 || got[0].Address != "rtsp://192.0.2.51/one" {
		t.Fatalf("got %+v", got)
	}
}

func TestTimeAlwaysMovesForward(t *testing.T) {
	for _, test := range []struct{ last, next, want uint32 }{
		{1000, 7000, 6000}, {1000, 1000, catchUpStep}, {1000, 900, usualStep}, {0xffffff00, 0x100, 0x200}, {0, 11 * clockRate, usualStep},
	} {
		if got := stepBetween(test.last, test.next); got != test.want {
			t.Errorf("%d to %d: got %d, want %d", test.last, test.next, got, test.want)
		}
	}
}
