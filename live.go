package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtph264"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/pion/ice/v4"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

const (
	answerTimeout  = 12 * time.Second
	connectTimeout = 15 * time.Second
	keepWarm       = time.Minute
	mostWaiting    = 128
	mostRecent     = 600
	mostRecentSize = 24 << 20
	clockRate      = 90000
	catchUpStep    = clockRate / 1000
	catchUpPause   = time.Millisecond
	usualStep      = clockRate / 25
)

var (
	errCameraSilent   = errors.New("the camera does not answer")
	errCameraPassword = errors.New("the camera refused the user or password")
	errCameraPath     = errors.New("the camera does not know this address")
	errCameraH265     = errors.New("the camera sends H.265")
	errCameraFormat   = errors.New("the camera sends no H.264")
)

type frame struct {
	units [][]byte
	time  uint32
	isKey bool
}

// live reads each watched camera once and passes its video, untouched, to every viewer over WebRTC.
type live struct {
	mutex   sync.Mutex
	api     *webrtc.API
	streams map[string]*stream
	warm    time.Duration
}

// newLive answers viewers on the UDP side of the given addresses. It only ever replies to viewers, never calls them.
func newLive(addresses ...string) (*live, error) {
	var ports []ice.UDPMux
	for _, address := range addresses {
		connection, err := net.ListenPacket("udp4", address)
		if err != nil {
			for _, port := range ports {
				port.Close()
			}
			return nil, err
		}
		ports = append(ports, webrtc.NewICEUDPMux(nil, connection))
	}
	settings := webrtc.SettingEngine{}
	settings.SetLite(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetICETimeouts(5*time.Second, 10*time.Second, 2*time.Second)
	settings.SetICEUDPMux(ice.NewMultiUDPMuxDefault(ports...))
	return &live{api: webrtc.NewAPI(webrtc.WithSettingEngine(settings)), streams: map[string]*stream{}, warm: keepWarm}, nil
}

func (l *live) join(ctx context.Context, camera camera, offer string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	source := l.enter(camera)
	answer, err := l.connect(ctx, source, offer)
	if err != nil {
		l.leave(source)
		return "", err
	}
	return answer, nil
}

// enter counts one more viewer in, and opens the camera for the first.
func (l *live) enter(camera camera) *stream {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	source := l.streams[camera.ID]
	if source == nil {
		source = &stream{id: camera.ID, ready: make(chan struct{}), stop: make(chan struct{}), done: make(chan struct{}), viewers: map[*viewer]bool{}}
		l.streams[camera.ID] = source
		go func() {
			err := source.read(camera.Address)
			l.forget(source)
			source.finish(err)
			if !source.isStopped() {
				fmt.Fprintf(os.Stderr, "3dprinter-status: camera %q: %s\n", camera.Name, hidePassword(err, camera.Address))
			}
		}()
	}
	source.count++
	if source.idle != nil {
		source.idle.Stop()
		source.idle = nil
	}
	return source
}

func (l *live) leave(source *stream) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	source.count--
	if source.count > 0 || l.streams[source.id] != source {
		return
	}
	source.idle = time.AfterFunc(l.warm, func() {
		l.mutex.Lock()
		defer l.mutex.Unlock()
		if source.count == 0 && l.streams[source.id] == source {
			delete(l.streams, source.id)
			source.end()
		}
	})
}

func (l *live) forget(source *stream) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.streams[source.id] == source {
		delete(l.streams, source.id)
	}
}

func (l *live) drop(id string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if source := l.streams[id]; source != nil {
		delete(l.streams, id)
		source.end()
	}
}

func (l *live) connect(ctx context.Context, source *stream, offer string) (string, error) {
	select {
	case <-source.ready:
	case <-source.done:
		return "", source.err
	case <-ctx.Done():
		return "", errCameraSilent
	}
	peer, err := l.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", err
	}
	answer, err := l.answer(ctx, peer, source, offer)
	if err != nil {
		peer.Close()
		return "", err
	}
	return answer, nil
}

func (l *live) answer(ctx context.Context, peer *webrtc.PeerConnection, source *stream, offer string) (string, error) {
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: clockRate, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
	}, "video", "camera")
	if err != nil {
		return "", err
	}
	if err := peer.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return "", err
	}
	sender, err := peer.AddTrack(track)
	if err != nil {
		return "", err
	}
	packer := &rtph264.Encoder{PayloadType: 96, PayloadMaxSize: 1180, PacketizationMode: 1}
	if err := packer.Init(); err != nil {
		return "", err
	}
	description, err := peer.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	watching := &viewer{track: track, packer: packer, frames: make(chan frame, mostWaiting), connected: make(chan struct{}), gone: make(chan struct{})}
	peer.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateConnected:
			watching.connectOnce.Do(func() { close(watching.connected) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			watching.goneOnce.Do(func() { close(watching.gone) })
		}
	})
	gathered := webrtc.GatheringCompletePromise(peer)
	if err := peer.SetLocalDescription(description); err != nil {
		return "", err
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	// The interceptors that resend lost packets work only while this is read.
	go func() {
		buffer := make([]byte, 1500)
		for {
			if _, _, err := sender.Read(buffer); err != nil {
				return
			}
		}
	}()
	go func() {
		watching.show(source)
		peer.Close()
		l.leave(source)
	}()
	return peer.LocalDescription().SDP, nil
}

type stream struct {
	id    string
	ready chan struct{}
	stop  chan struct{}
	done  chan struct{}
	err   error

	// Guarded by live.mutex.
	count int
	idle  *time.Timer

	stopOnce sync.Once
	mutex    sync.Mutex
	viewers  map[*viewer]bool
	recent   []frame
	size     int
}

func (s *stream) end() { s.stopOnce.Do(func() { close(s.stop) }) }

func (s *stream) isStopped() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

func (s *stream) finish(err error) {
	s.err = err
	close(s.done)
}

func (s *stream) read(address string) error {
	parsed, err := base.ParseURL(address)
	if err != nil {
		return errCameraAddress
	}
	overTCP := gortsplib.ProtocolTCP
	client := &gortsplib.Client{Scheme: parsed.Scheme, Host: parsed.Host, Protocol: &overTCP, UserAgent: "3dprinter-status"}
	if err := client.Start(); err != nil {
		return sortError(err)
	}
	defer client.Close()
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-s.stop:
			client.Close()
		case <-finished:
		}
	}()
	found, _, err := client.Describe(parsed)
	if err != nil {
		return sortError(err)
	}
	var video *format.H264
	media := found.FindFormat(&video)
	if media == nil {
		var other *format.H265
		if found.FindFormat(&other) != nil {
			return errCameraH265
		}
		return errCameraFormat
	}
	decoder, err := video.CreateDecoder()
	if err != nil {
		return err
	}
	if _, err := client.Setup(found.BaseURL, media, 0, 0); err != nil {
		return sortError(err)
	}
	sps, pps := video.SafeParams()
	client.OnPacketRTP(media, video, func(packet *rtp.Packet) {
		units, at, err := decoder.Decode2(packet)
		if err != nil {
			return
		}
		fresh := frame{time: at}
		for _, unit := range units {
			if len(unit) == 0 {
				continue
			}
			switch h264.NALUType(unit[0] & 0x1f) {
			case h264.NALUTypeSPS:
				sps = unit
			case h264.NALUTypePPS:
				pps = unit
			case h264.NALUTypeAccessUnitDelimiter:
			case h264.NALUTypeIDR:
				fresh.isKey = true
				fresh.units = append(fresh.units, unit)
			default:
				fresh.units = append(fresh.units, unit)
			}
		}
		if len(fresh.units) == 0 {
			return
		}
		if fresh.isKey && sps != nil && pps != nil {
			fresh.units = append([][]byte{sps, pps}, fresh.units...)
		}
		s.pass(fresh)
	})
	if _, err := client.Play(nil); err != nil {
		return sortError(err)
	}
	close(s.ready)
	return sortError(client.Wait())
}

// pass keeps the video since the last key frame, so that a new viewer starts at once, and hands the frame to everyone.
func (s *stream) pass(fresh frame) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if fresh.isKey {
		s.recent, s.size = nil, 0
	}
	if fresh.isKey || len(s.recent) > 0 {
		s.recent = append(s.recent, fresh)
		for _, unit := range fresh.units {
			s.size += len(unit)
		}
		if len(s.recent) > mostRecent || s.size > mostRecentSize {
			s.recent, s.size = nil, 0
		}
	}
	for watching := range s.viewers {
		watching.offer(fresh)
	}
}

type viewer struct {
	track  *webrtc.TrackLocalStaticRTP
	packer *rtph264.Encoder
	frames chan frame

	// Guarded by stream.mutex. Set until the next key frame: what comes before it cannot be shown.
	isLost bool

	connected   chan struct{}
	gone        chan struct{}
	connectOnce sync.Once
	goneOnce    sync.Once
}

// offer never waits: a viewer that falls behind loses frames instead of falling further behind.
func (v *viewer) offer(fresh frame) {
	if v.isLost && !fresh.isKey {
		return
	}
	select {
	case v.frames <- fresh:
		v.isLost = false
	default:
		v.isLost = true
	}
}

func (v *viewer) show(source *stream) {
	select {
	case <-v.connected:
	case <-v.gone:
		return
	case <-source.done:
		return
	case <-time.After(connectTimeout):
		return
	}
	source.mutex.Lock()
	recent := source.recent[:len(source.recent):len(source.recent)]
	v.isLost = len(recent) == 0
	source.viewers[v] = true
	source.mutex.Unlock()
	defer func() {
		source.mutex.Lock()
		delete(source.viewers, v)
		source.mutex.Unlock()
	}()
	var at, last uint32
	for index, old := range recent {
		if index > 0 {
			at += catchUpStep
			time.Sleep(catchUpPause)
		}
		last = old.time
		if v.send(old, at) != nil {
			return
		}
	}
	isFirst := true
	for {
		select {
		case fresh := <-v.frames:
			step := stepBetween(last, fresh.time)
			if isFirst {
				step = usualStep
			}
			isFirst = false
			at, last = at+step, fresh.time
			if v.send(fresh, at) != nil {
				return
			}
		case <-v.gone:
			return
		case <-source.done:
			return
		}
	}
}

// stepBetween always moves forward: some cameras repeat a timestamp, and browsers drop a second frame with the same one.
func stepBetween(last, next uint32) uint32 {
	switch step := next - last; {
	case step == 0:
		return catchUpStep
	case step > 10*clockRate:
		return usualStep
	default:
		return step
	}
}

func (v *viewer) send(shown frame, at uint32) error {
	packets, err := v.packer.Encode(shown.units)
	if err != nil {
		return err
	}
	for _, packet := range packets {
		packet.Timestamp = at
		if err := v.track.WriteRTP(packet); err != nil {
			return err
		}
	}
	return nil
}

func sortError(err error) error {
	var answer liberrors.ErrClientBadStatusCode
	var setup liberrors.ErrClientAuthSetup
	switch {
	case err == nil:
		return nil
	case errors.As(err, &setup), errors.As(err, &answer) && (answer.Code == base.StatusUnauthorized || answer.Code == base.StatusForbidden):
		return fmt.Errorf("%w: %v", errCameraPassword, err)
	case errors.As(err, &answer) && (answer.Code == base.StatusNotFound || answer.Code == base.StatusBadRequest):
		return fmt.Errorf("%w: %v", errCameraPath, err)
	}
	return fmt.Errorf("%w: %v", errCameraSilent, err)
}

func hidePassword(err error, address string) string {
	if err == nil {
		return "closed"
	}
	text := strings.ReplaceAll(err.Error(), address, "rtsp://…")
	parsed, parseErr := url.Parse(address)
	if parseErr != nil || parsed.User == nil {
		return text
	}
	text = strings.ReplaceAll(text, parsed.User.String()+"@", "")
	if password, _ := parsed.User.Password(); password != "" {
		text = strings.ReplaceAll(text, password, "…")
	}
	return text
}
