// Package mqtt is the small part of MQTT 3.1.1 that printers need: sign in, listen, and send without waiting for a receipt.
package mqtt

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	biggestPacket = 8 << 20
	writeTimeout  = 8 * time.Second
)

const (
	Connect   = 0x10
	ConnAck   = 0x20
	Publish   = 0x30
	Subscribe = 0x82
	SubAck    = 0x90
	Ping      = 0xC0
)

var ErrRefused = errors.New("the user or password was refused")

func Text(value string) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(value))), value...)
}

func Packet(kind byte, parts ...[]byte) []byte {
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

func ReadPacket(from *bufio.Reader) (byte, []byte, error) {
	kind, err := from.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	size, err := binary.ReadUvarint(from)
	if err != nil {
		return 0, nil, err
	}
	if size > biggestPacket {
		return 0, nil, errors.New("the message is too big")
	}
	body := make([]byte, size)
	_, err = io.ReadFull(from, body)
	return kind, body, err
}

// Conn is a signed-in connection. One goroutine may read while another writes.
type Conn struct {
	raw    net.Conn
	reader *bufio.Reader
}

type Login struct{ ClientID, User, Password string }

// Open signs in over a connection that is already encrypted. It closes the connection if that fails.
func Open(raw net.Conn, login Login, timeout time.Duration) (*Conn, error) {
	opened := &Conn{raw: raw, reader: bufio.NewReader(raw)}
	raw.SetDeadline(time.Now().Add(timeout))
	const cleanWithUserAndPassword = 0xC2
	_, err := raw.Write(Packet(Connect, Text("MQTT"), []byte{4, cleanWithUserAndPassword, 0, 60}, Text(login.ClientID), Text(login.User), Text(login.Password)))
	if err == nil {
		var kind byte
		var body []byte
		kind, body, err = ReadPacket(opened.reader)
		switch {
		case err != nil:
		case kind != ConnAck || len(body) != 2:
			err = errors.New("unexpected answer")
		case body[1] == 4 || body[1] == 5:
			err = ErrRefused
		case body[1] != 0:
			err = fmt.Errorf("connection refused with code %d", body[1])
		}
	}
	if err != nil {
		raw.Close()
		return nil, err
	}
	raw.SetDeadline(time.Time{})
	return opened, nil
}

func (c *Conn) Close() error { return c.raw.Close() }

func (c *Conn) send(content []byte) error {
	c.raw.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.raw.Write(content)
	return err
}

func (c *Conn) Subscribe(topic string) error {
	return c.send(Packet(Subscribe, []byte{0, 1}, Text(topic), []byte{0}))
}

func (c *Conn) Publish(topic string, content []byte) error {
	return c.send(Packet(Publish, Text(topic), content))
}

func (c *Conn) Ping() error { return c.send(Packet(Ping)) }

// Next waits for the next packet. The topic is empty when it is not a message.
func (c *Conn) Next(until time.Time) (kind byte, topic string, content []byte, err error) {
	c.raw.SetReadDeadline(until)
	kind, body, err := ReadPacket(c.reader)
	if err != nil {
		return 0, "", nil, err
	}
	if kind&0xF0 == Publish {
		topic, content = split(kind, body)
	}
	return kind & 0xF0, topic, content, nil
}

func split(kind byte, body []byte) (string, []byte) {
	if len(body) < 2 {
		return "", nil
	}
	end := 2 + int(binary.BigEndian.Uint16(body))
	start := end
	if kind&0x06 != 0 {
		start += 2
	}
	if start > len(body) {
		return "", nil
	}
	return string(body[2:end]), body[start:]
}
