package bambu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

const (
	pingEvery = 20 * time.Second
	// Asking for everything more often slows the small printers down.
	askEvery    = 5 * time.Minute
	longSilence = time.Minute
	retryAfter  = 10 * time.Second
	// A short break in the connection is not a printer that was turned off.
	offlineAfter = 45 * time.Second
)

type Printer struct {
	Serial, Name, Address, Code, Pin string
}

// Client keeps one printer's status up to date until its context ends.
type Client struct {
	printer Printer
	saveJob func(Job)
	camera  camera
	files   sync.Mutex

	mutex       sync.Mutex
	now         report
	job         Job
	isConnected bool
	lastHeard   time.Time
	problem     string
}

func New(printer Printer, job Job, saveJob func(Job)) *Client {
	client := &Client{printer: printer, job: job, saveJob: saveJob}
	client.camera.printer = printer
	return client
}

// Check signs in once and returns the printer's serial number and the pin of its certificate.
func Check(ctx context.Context, address, code string) (serial, pin string, err error) {
	opened, err := logIn(ctx, net.JoinHostPort(address, statusPort), "", "", code)
	if err != nil {
		return "", "", err
	}
	defer opened.connection.Close()
	return opened.serial, opened.pin, nil
}

func (c *Client) Status() anycubic.Status {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	isOnline := c.now.State != "" && (c.isConnected || time.Since(c.lastHeard) < offlineAfter)
	return statusOf(c.printer, c.now, c.job, isOnline)
}

func (c *Client) hear(message []byte, at time.Time) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if !c.now.merge(message) || c.now.State == "" {
		return
	}
	c.isConnected, c.lastHeard = true, at
	if job := c.job.next(c.now, at); job != c.job {
		c.job = job
		c.saveJob(job)
	}
}

func (c *Client) Run(ctx context.Context) {
	for ctx.Err() == nil {
		err := c.listen(ctx, net.JoinHostPort(c.printer.Address, statusPort))
		c.mutex.Lock()
		c.isConnected = false
		problem := ""
		if err != nil && !errors.Is(err, ErrSilent) {
			problem = err.Error()
		}
		isNew := problem != "" && problem != c.problem
		c.problem = problem
		c.mutex.Unlock()
		if isNew && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "3dprinter-status: %s: %s\n", c.printer.Name, problem)
		}
		select {
		case <-ctx.Done():
		case <-time.After(retryAfter):
		}
	}
}

func (c *Client) listen(ctx context.Context, address string) error {
	opened, err := logIn(ctx, address, c.printer.Serial, c.printer.Pin, c.printer.Code)
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { opened.connection.Close() })()
	defer opened.connection.Close()
	if err := errors.Join(opened.subscribe(), opened.askAll()); err != nil {
		return fmt.Errorf("%w: %w", ErrSilent, err)
	}
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		ping, ask := time.NewTicker(pingEvery), time.NewTicker(askEvery)
		defer ping.Stop()
		defer ask.Stop()
		for {
			var err error
			select {
			case <-ended:
				return
			case <-ping.C:
				err = opened.send(packet(packetPing))
			case <-ask.C:
				err = opened.askAll()
			}
			if err != nil {
				opened.connection.Close()
				return
			}
		}
	}()
	for {
		opened.connection.SetReadDeadline(time.Now().Add(longSilence))
		kind, body, err := readPacket(opened.reader)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrSilent, err)
		}
		if message, isMessage := messageOf(kind, body); isMessage {
			c.hear(message, time.Now())
		}
	}
}
