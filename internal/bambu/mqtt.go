package bambu

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/mqtt"
)

const (
	user        = "bblp"
	statusPort  = "8883"
	cameraPort  = "6000"
	dialTimeout = 8 * time.Second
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

// session is one connection for the status. The program only listens: the one thing it ever asks for is the full status.
type session struct {
	*mqtt.Conn
	serial string
	pin    string
}

func logIn(ctx context.Context, address, serial, pin, code string) (*session, error) {
	connection, err := dial(ctx, address, serial, pin)
	if err != nil {
		return nil, err
	}
	leaf := connection.ConnectionState().PeerCertificates[0]
	opened, err := mqtt.Open(connection, mqtt.Login{ClientID: fmt.Sprintf("status-%d", time.Now().UnixNano()), User: user, Password: code}, dialTimeout)
	if errors.Is(err, mqtt.ErrRefused) {
		return nil, ErrCode
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSilent, err)
	}
	return &session{Conn: opened, serial: leaf.Subject.CommonName, pin: pinOf(leaf)}, nil
}

func (s *session) subscribe() error { return s.Subscribe("device/" + s.serial + "/report") }

func (s *session) askAll() error {
	return s.Publish("device/"+s.serial+"/request", []byte(`{"pushing":{"sequence_id":"0","command":"pushall"}}`))
}
