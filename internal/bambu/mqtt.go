package bambu

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	user          = "bblp"
	statusPort    = "8883"
	cameraPort    = "6000"
	dialTimeout   = 8 * time.Second
	biggestPacket = 1 << 20
)

const (
	packetConnect   = 0x10
	packetConnAck   = 0x20
	packetPublish   = 0x30
	packetSubscribe = 0x82
	packetPing      = 0xC0
)

var (
	ErrSilent   = errors.New("the printer does not answer")
	ErrCode     = errors.New("the printer refused the access code")
	ErrIdentity = errors.New("another device answers at this address")
)

func pinOf(certificate *x509.Certificate) string {
	sum := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// tlsConfig checks the printer's certificate against the one seen when it was added: Bambu Lab's own authority signs it,
// and it names the serial number. Without a pin, any printer is accepted.
func tlsConfig(serial, pin string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
		VerifyConnection: func(state tls.ConnectionState) error {
			leaf := state.PeerCertificates[0]
			if leaf.Subject.CommonName == "" || pin != "" && (leaf.Subject.CommonName != serial || pinOf(leaf) != pin) {
				return ErrIdentity
			}
			return nil
		},
	}
}

func dial(ctx context.Context, address, serial, pin string) (*tls.Conn, error) {
	return dialWith(ctx, address, tlsConfig(serial, pin))
}

func dialWith(ctx context.Context, address string, config *tls.Config) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	connection, err := (&tls.Dialer{Config: config}).DialContext(ctx, "tcp", address)
	if errors.Is(err, ErrIdentity) {
		return nil, ErrIdentity
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSilent, err)
	}
	return connection.(*tls.Conn), nil
}

func text(value string) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(value))), value...)
}

func packet(kind byte, parts ...[]byte) []byte {
	size := 0
	for _, part := range parts {
		size += len(part)
	}
	result := binary.AppendUvarint([]byte{kind}, uint64(size))
	for _, part := range parts {
		result = append(result, part...)
	}
	return result
}

func readPacket(from *bufio.Reader) (byte, []byte, error) {
	kind, err := from.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	size, err := binary.ReadUvarint(from)
	if err != nil {
		return 0, nil, err
	}
	if size > biggestPacket {
		return 0, nil, errors.New("the printer sent too much")
	}
	body := make([]byte, size)
	_, err = io.ReadFull(from, body)
	return kind, body, err
}

// messageOf takes the content out of a PUBLISH packet.
func messageOf(kind byte, body []byte) ([]byte, bool) {
	if kind&0xF0 != packetPublish || len(body) < 2 {
		return nil, false
	}
	start := 2 + int(binary.BigEndian.Uint16(body))
	if kind&0x06 != 0 {
		start += 2
	}
	if start > len(body) {
		return nil, false
	}
	return body[start:], true
}

// session is one MQTT 3.1.1 connection. The program only listens: the one thing it ever asks for is the full status.
type session struct {
	connection *tls.Conn
	reader     *bufio.Reader
	serial     string
	pin        string
}

func logIn(ctx context.Context, address, serial, pin, code string) (*session, error) {
	connection, err := dial(ctx, address, serial, pin)
	if err != nil {
		return nil, err
	}
	leaf := connection.ConnectionState().PeerCertificates[0]
	opened := &session{connection: connection, reader: bufio.NewReader(connection), serial: leaf.Subject.CommonName, pin: pinOf(leaf)}
	connection.SetDeadline(time.Now().Add(dialTimeout))
	const cleanWithUserAndPassword = 0xC2
	hello := packet(packetConnect, text("MQTT"), []byte{4, cleanWithUserAndPassword, 0, 60}, text(fmt.Sprintf("status-%d", time.Now().UnixNano())), text(user), text(code))
	if _, err = connection.Write(hello); err == nil {
		var kind byte
		var body []byte
		kind, body, err = readPacket(opened.reader)
		switch {
		case err != nil:
		case kind != packetConnAck || len(body) != 2:
			err = errors.New("unexpected answer")
		case body[1] == 4 || body[1] == 5:
			connection.Close()
			return nil, ErrCode
		case body[1] != 0:
			err = fmt.Errorf("connection refused with code %d", body[1])
		}
	}
	if err != nil {
		connection.Close()
		return nil, fmt.Errorf("%w: %w", ErrSilent, err)
	}
	return opened, nil
}

func (s *session) subscribe() error {
	return s.send(packet(packetSubscribe, []byte{0, 1}, text("device/"+s.serial+"/report"), []byte{0}))
}

func (s *session) askAll() error {
	return s.send(packet(packetPublish, text("device/"+s.serial+"/request"), []byte(`{"pushing":{"sequence_id":"0","command":"pushall"}}`)))
}

func (s *session) send(content []byte) error {
	s.connection.SetWriteDeadline(time.Now().Add(dialTimeout))
	_, err := s.connection.Write(content)
	return err
}
