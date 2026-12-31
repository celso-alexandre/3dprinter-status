package bambu

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	filesPort    = "990"
	filesTimeout = 20 * time.Second
	mostFiles    = 5000
	deepest      = 3
)

var (
	ErrPrinting = errors.New("the printer is printing")
	ErrNoFile   = errors.New("no such file on the printer")
)

type Kind string

const (
	Model Kind = "model"
	Video Kind = "video"
	Other Kind = "other"
)

type File struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Kind Kind   `json:"kind"`
}

func kindOf(name string) Kind {
	switch strings.ToLower(path.Ext(name)) {
	case ".3mf", ".gcode", ".stl", ".step", ".stp":
		return Model
	case ".mp4", ".avi":
		return Video
	}
	return Other
}

// ftp is a session with the printer's memory card: FTP inside TLS from the first byte.
type ftp struct {
	printer Printer
	config  *tls.Config
	control *textproto.Conn
	raw     net.Conn
}

func openFiles(ctx context.Context, printer Printer, address string) (*ftp, error) {
	config := tlsConfig(printer.Serial, printer.Pin)
	// The printer wants each transfer to continue the TLS session of the first connection.
	config.ServerName, config.ClientSessionCache = printer.Serial, tls.NewLRUClientSessionCache(4)
	connection, err := dialWith(ctx, address, config)
	if err != nil {
		return nil, err
	}
	connection.SetDeadline(time.Now().Add(filesTimeout))
	opened := &ftp{printer: printer, config: config, control: textproto.NewConn(connection), raw: connection}
	if _, _, err := opened.control.ReadResponse(220); err != nil {
		opened.close()
		return nil, fmt.Errorf("%w: %w", ErrSilent, err)
	}
	_, err = opened.ask(331, "USER "+user)
	if err == nil {
		if _, err = opened.ask(230, "PASS "+printer.Code); err != nil {
			err = ErrCode
		}
	}
	for _, command := range []string{"PBSZ 0", "PROT P", "TYPE I"} {
		if err == nil {
			_, err = opened.ask(200, command)
		}
	}
	if err != nil {
		opened.close()
		return nil, err
	}
	return opened, nil
}

func (f *ftp) close() { f.control.Close() }

func (f *ftp) ask(want int, command string) (string, error) {
	if strings.ContainsAny(command, "\r\n\x00") {
		return "", ErrNoFile
	}
	f.raw.SetDeadline(time.Now().Add(filesTimeout))
	if err := f.control.PrintfLine("%s", command); err != nil {
		return "", err
	}
	_, message, err := f.control.ReadResponse(want)
	return message, err
}

// passivePort reads only the port: the transfer always goes to the printer itself, whatever address it names.
func passivePort(message string) (string, error) {
	start, end := strings.IndexByte(message, '('), strings.IndexByte(message, ')')
	if start < 0 || end < start {
		return "", errors.New("unexpected answer to PASV")
	}
	parts := strings.Split(message[start+1:end], ",")
	if len(parts) != 6 {
		return "", errors.New("unexpected answer to PASV")
	}
	high, errHigh := strconv.ParseUint(parts[4], 10, 8)
	low, errLow := strconv.ParseUint(parts[5], 10, 8)
	return strconv.FormatUint(high<<8|low, 10), errors.Join(errHigh, errLow)
}

func (f *ftp) list(ctx context.Context, folder string) ([]string, error) {
	message, err := f.ask(227, "PASV")
	if err != nil {
		return nil, err
	}
	port, err := passivePort(message)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(f.raw.RemoteAddr().String())
	if err != nil {
		return nil, err
	}
	plain, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	defer plain.Close()
	plain.SetDeadline(time.Now().Add(filesTimeout))
	if _, err := f.ask(150, "LIST "+folder); err != nil {
		return nil, err
	}
	data := tls.Client(plain, f.config)
	if err := data.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	var lines []string
	scanner := bufio.NewScanner(io.LimitReader(data, 4<<20))
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	data.Close()
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	_, _, err = f.control.ReadResponse(226)
	return lines, err
}

type entry struct {
	name     string
	size     int64
	isFolder bool
}

// entryOf reads a line such as "-rw-rw-rw-   1 root  root   1048576 Jan 01 00:00 cube one.gcode.3mf".
func entryOf(line string) (entry, bool) {
	rest, fields := line, make([]string, 0, 8)
	for len(fields) < 8 {
		rest = strings.TrimLeft(rest, " ")
		end := strings.IndexByte(rest, ' ')
		if end < 0 {
			return entry{}, false
		}
		fields, rest = append(fields, rest[:end]), rest[end:]
	}
	name := strings.TrimPrefix(rest, " ")
	size, err := strconv.ParseInt(fields[4], 10, 64)
	isKnown := fields[0][0] == '-' || fields[0][0] == 'd'
	if err != nil || !isKnown || name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return entry{}, false
	}
	return entry{name: name, size: size, isFolder: fields[0][0] == 'd'}, true
}

func (f *ftp) all(ctx context.Context, folder string, depth int) ([]File, error) {
	lines, err := f.list(ctx, folder)
	if err != nil {
		return nil, err
	}
	var files []File
	for _, line := range lines {
		found, isEntry := entryOf(line)
		if !isEntry {
			continue
		}
		full := path.Join(folder, found.name)
		if !found.isFolder {
			files = append(files, File{Path: full, Size: found.size, Kind: kindOf(found.name)})
		} else if depth < deepest {
			inside, err := f.all(ctx, full, depth+1)
			if err != nil {
				return nil, err
			}
			files = append(files, inside...)
		}
		if len(files) > mostFiles {
			return nil, errors.New("too many files on the printer")
		}
	}
	return files, nil
}

// Files lists everything on the printer's memory card.
func (c *Client) Files(ctx context.Context) ([]File, error) {
	return c.filesAt(ctx, net.JoinHostPort(c.printer.Address, filesPort))
}

func (c *Client) filesAt(ctx context.Context, address string) ([]File, error) {
	c.files.Lock()
	defer c.files.Unlock()
	opened, err := openFiles(ctx, c.printer, address)
	if err != nil {
		return nil, err
	}
	defer opened.close()
	defer context.AfterFunc(ctx, opened.close)()
	return opened.all(ctx, "/", 0)
}

// Delete removes prints and videos that the printer itself lists, and nothing else. It refuses while a print is on or its state is not known.
func (c *Client) Delete(ctx context.Context, paths []string) (int, error) {
	return c.deleteAt(ctx, net.JoinHostPort(c.printer.Address, filesPort), paths)
}

func (c *Client) isFree() bool {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.isConnected && (c.now.State == "IDLE" || c.now.hasEnded())
}

func (c *Client) deleteAt(ctx context.Context, address string, paths []string) (int, error) {
	c.files.Lock()
	defer c.files.Unlock()
	opened, err := openFiles(ctx, c.printer, address)
	if err != nil {
		return 0, err
	}
	defer opened.close()
	defer context.AfterFunc(ctx, opened.close)()
	files, err := opened.all(ctx, "/", 0)
	if err != nil {
		return 0, err
	}
	for _, wanted := range paths {
		if !slices.ContainsFunc(files, func(file File) bool { return file.Path == wanted && file.Kind != Other }) {
			return 0, ErrNoFile
		}
	}
	for done, wanted := range paths {
		if !c.isFree() {
			return done, ErrPrinting
		}
		if _, err := opened.ask(250, "DELE "+wanted); err != nil {
			return done, err
		}
	}
	return len(paths), nil
}
