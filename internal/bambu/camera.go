package bambu

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	biggestPicture = 4 << 20
	pictureTimeout = 15 * time.Second
)

var errNotPicture = errors.New("the camera sent something that is not a picture")

// camera reads the printer's camera once, however many people watch, and only while someone does.
// The A1 and P1 send separate JPEG pictures, not video.
type camera struct {
	printer Printer
	mutex   sync.Mutex
	current *showing
}

type showing struct {
	stop    context.CancelFunc
	viewers map[chan []byte]bool
}

// Watch returns pictures until leave is called or the camera stops, which closes the channel.
func (c *Client) Watch() (pictures <-chan []byte, leave func()) {
	return c.camera.watch(net.JoinHostPort(c.printer.Address, cameraPort))
}

func (c *camera) watch(address string) (<-chan []byte, func()) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.current == nil {
		ctx, stop := context.WithCancel(context.Background())
		c.current = &showing{stop: stop, viewers: map[chan []byte]bool{}}
		go c.show(ctx, c.current, address)
	}
	joined, viewer := c.current, make(chan []byte, 1)
	joined.viewers[viewer] = true
	return viewer, func() {
		c.mutex.Lock()
		defer c.mutex.Unlock()
		if !joined.viewers[viewer] {
			return
		}
		delete(joined.viewers, viewer)
		if len(joined.viewers) == 0 {
			joined.stop()
			if c.current == joined {
				c.current = nil
			}
		}
	}
}

func (c *camera) show(ctx context.Context, mine *showing, address string) {
	err := c.read(ctx, address, func(picture []byte) {
		c.mutex.Lock()
		defer c.mutex.Unlock()
		for viewer := range mine.viewers {
			select {
			case <-viewer: // A slow viewer skips to the newest picture.
			default:
			}
			viewer <- picture
		}
	})
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "3dprinter-status: camera of %s: %v\n", c.printer.Name, err)
	}
	mine.stop()
	for viewer := range mine.viewers {
		close(viewer)
		delete(mine.viewers, viewer)
	}
	if c.current == mine {
		c.current = nil
	}
}

func signInPacket(code string) []byte {
	content := make([]byte, 80)
	binary.LittleEndian.PutUint32(content[0:], 0x40)
	binary.LittleEndian.PutUint32(content[4:], 0x3000)
	copy(content[16:48], user)
	copy(content[48:80], code)
	return content
}

func (c *camera) read(ctx context.Context, address string, show func([]byte)) error {
	connection, err := dial(ctx, address, c.printer.Serial, c.printer.Pin)
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { connection.Close() })()
	defer connection.Close()
	connection.SetDeadline(time.Now().Add(pictureTimeout))
	if _, err := connection.Write(signInPacket(c.printer.Code)); err != nil {
		return err
	}
	header := make([]byte, 16)
	for {
		connection.SetDeadline(time.Now().Add(pictureTimeout))
		if _, err := io.ReadFull(connection, header); err != nil {
			return err
		}
		size := binary.LittleEndian.Uint32(header)
		if size > biggestPicture {
			return errNotPicture
		}
		picture := make([]byte, size)
		if _, err := io.ReadFull(connection, picture); err != nil {
			return err
		}
		if !bytes.HasPrefix(picture, []byte{0xFF, 0xD8}) || !bytes.HasSuffix(picture, []byte{0xFF, 0xD9}) {
			return errNotPicture
		}
		show(picture)
	}
}
