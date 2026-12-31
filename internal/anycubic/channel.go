package anycubic

import (
	"context"
	"crypto"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/mqtt"
)

const (
	channelHost    = "mqtt-universe.anycubic.com"
	channelPort    = "8883"
	channelPrefix  = "anycubic/anycubicCloud/v1/"
	channelTimeout = 10 * time.Second
	answerTimeout  = 20 * time.Second

	pathUser = "/user/profile/userInfo"
)

var (
	ErrNoChannel = errors.New("the certificate for Anycubic's message channel is missing")
	ErrNoPrinter = errors.New("no such Anycubic printer")
	ErrNoAnswer  = errors.New("the printer did not answer through Anycubic's cloud")
)

// Channel holds what every copy of Anycubic's slicer carries to reach the message channel: their authority, and a client certificate with its key.
type Channel struct {
	authority *x509.Certificate
	client    tls.Certificate
	address   string
}

// LoadChannel reads one PEM file with the authority, the client certificate and its key.
func LoadChannel(path string) (*Channel, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoChannel, err)
	}
	var authority, client *x509.Certificate
	var clientPEM, keyPEM []byte
	for block, rest := pem.Decode(content); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			keyPEM = pem.EncodeToMemory(block)
			continue
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		if string(certificate.RawSubject) == string(certificate.RawIssuer) {
			authority = certificate
		} else {
			client, clientPEM = certificate, pem.EncodeToMemory(block)
		}
	}
	if authority == nil || client == nil || keyPEM == nil {
		return nil, fmt.Errorf("%w: %s is not complete", ErrNoChannel, path)
	}
	pair, err := tls.X509KeyPair(clientPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	return &Channel{authority: authority, client: pair, address: channelHost + ":" + channelPort}, nil
}

// isSigned accepts SHA-1, which Go refuses by itself: Anycubic's certificates still use it, and only their one authority is trusted here.
func (c *Channel) isSigned(certificate *x509.Certificate) error {
	if certificate.SignatureAlgorithm != x509.SHA1WithRSA {
		return certificate.CheckSignatureFrom(c.authority)
	}
	key, isRSA := c.authority.PublicKey.(*rsa.PublicKey)
	if !isRSA {
		return errors.New("unexpected authority key")
	}
	sum := sha1.Sum(certificate.RawTBSCertificate)
	return rsa.VerifyPKCS1v15(key, crypto.SHA1, sum[:], certificate.Signature)
}

// isNamed also reads the old name field, the only one Anycubic's certificate fills in.
func isNamed(certificate *x509.Certificate, host string) error {
	if len(certificate.DNSNames) > 0 {
		return certificate.VerifyHostname(host)
	}
	name := certificate.Subject.CommonName
	_, parent, _ := strings.Cut(host, ".")
	if name != host && name != "*."+parent {
		return fmt.Errorf("the message channel's certificate is for %q", name)
	}
	return nil
}

func (c *Channel) config() *tls.Config {
	return &tls.Config{
		ServerName:           channelHost,
		MinVersion:           tls.VersionTLS12,
		InsecureSkipVerify:   true,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &c.client, nil },
		VerifyConnection: func(state tls.ConnectionState) error {
			leaf, now := state.PeerCertificates[0], time.Now()
			if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
				return errors.New("the message channel's certificate is out of date")
			}
			return errors.Join(isNamed(leaf, channelHost), c.isSigned(leaf))
		},
	}
}

func md5Hex(text string) string {
	sum := md5.Sum([]byte(text))
	return hex.EncodeToString(sum[:])
}

func (c *Channel) login(email, token string) (mqtt.Login, error) {
	key, isRSA := c.authority.PublicKey.(*rsa.PublicKey)
	if !isRSA {
		return mqtt.Login{}, errors.New("unexpected authority key")
	}
	sealed, err := rsa.EncryptPKCS1v15(rand.Reader, key, []byte(token))
	if err != nil {
		return mqtt.Login{}, err
	}
	name, password := md5Hex(email+deviceType), base64.StdEncoding.EncodeToString(sealed)
	// Anycubic accepts only this client ID, which the slicer uses too: an open slicer loses its channel for a moment.
	return mqtt.Login{ClientID: name, User: strings.Join([]string{"user", deviceType, email, md5Hex(name + password + name)}, "|"), Password: password}, nil
}

type message struct {
	Action string          `json:"action"`
	State  string          `json:"state"`
	Code   number          `json:"code"`
	Data   json.RawMessage `json:"data"`
}

// talk is an open channel to one printer.
type talk struct {
	client    *Client
	printerID int64
	conn      *mqtt.Conn
}

func (c *Client) talk(ctx context.Context, channel *Channel, printerID int64) (*talk, error) {
	var user struct {
		Email string `json:"user_email"`
	}
	if err := c.read(ctx, http.MethodGet, pathUser, nil, nil, &user); err != nil {
		return nil, err
	}
	printers, err := c.printers(ctx)
	if err != nil {
		return nil, err
	}
	var found *printer
	for index := range printers {
		if int64(printers[index].ID) == printerID {
			found = &printers[index]
		}
	}
	if found == nil || found.Key == "" || strings.ContainsAny(found.Key, "/#+") {
		return nil, ErrNoPrinter
	}
	login, err := channel.login(user.Email, c.token())
	if err != nil {
		return nil, err
	}
	dialContext, cancel := context.WithTimeout(ctx, channelTimeout)
	defer cancel()
	raw, err := (&tls.Dialer{Config: channel.config()}).DialContext(dialContext, "tcp", channel.address)
	if err != nil {
		return nil, fmt.Errorf("anycubic channel: %w", err)
	}
	conn, err := mqtt.Open(raw, login, channelTimeout)
	if err != nil {
		return nil, fmt.Errorf("anycubic channel: %w", err)
	}
	opened := &talk{client: c, printerID: printerID, conn: conn}
	name := fmt.Sprintf("%d/%s/#", found.MachineType, found.Key)
	for _, topic := range []string{channelPrefix + "printer/app/" + name, channelPrefix + "+/public/" + name} {
		if err := conn.Subscribe(topic); err != nil {
			conn.Close()
			return nil, err
		}
	}
	for waiting := 2; waiting > 0; {
		kind, _, _, err := conn.Next(time.Now().Add(channelTimeout))
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("anycubic channel: %w", err)
		}
		if kind == mqtt.SubAck {
			waiting--
		}
	}
	return opened, nil
}

// ask sends an order through the cloud and waits for the printer's own answer to it.
func (t *talk) ask(ctx context.Context, order int, action string, data any) (message, error) {
	var sent json.RawMessage
	if err := t.conn.Ping(); err != nil {
		return message{}, fmt.Errorf("%w: %w", ErrNoAnswer, err)
	}
	body := map[string]any{"order_id": order, "printer_id": t.printerID, "project_id": 0, "data": data}
	if err := t.client.read(ctx, http.MethodPost, pathOrder, nil, body, &sent); err != nil {
		return message{}, err
	}
	for until := time.Now().Add(answerTimeout); ; {
		_, topic, content, err := t.conn.Next(until)
		if err != nil {
			return message{}, fmt.Errorf("%w: %w", ErrNoAnswer, err)
		}
		if topic == "" {
			continue
		}
		var heard message
		if json.Unmarshal(content, &heard) == nil && heard.Action == action && heard.State != "" {
			return heard, nil
		}
	}
}
