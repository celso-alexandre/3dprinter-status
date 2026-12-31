package anycubic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

// These are the slicer's own order numbers.
const (
	orderListFiles  = 103
	orderDeleteFile = 104
	anyFileType     = -1

	// A slicer that is open takes the channel back, so a long deletion may need to connect again.
	mostConnections  = 5
	statusCheckEvery = 10
)

var (
	ErrNotFree  = errors.New("the printer is off or busy")
	ErrOff      = errors.New("the printer is off")
	ErrNoFile   = errors.New("no such file on the printer")
	errNotGone  = errors.New("the printer did not delete the file")
	errBadFiles = errors.New("the printer sent an unreadable file list")
)

type Kind string

const (
	Model Kind = "model"
	Video Kind = "video"
	Other Kind = "other"
)

// File is one file in a printer's own memory, of any brand.
type File struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	Kind Kind   `json:"kind"`
}

func KindOf(name string) Kind {
	switch strings.ToLower(path.Ext(name)) {
	case ".3mf", ".gcode", ".stl", ".step", ".stp":
		return Model
	case ".mp4", ".avi":
		return Video
	}
	return Other
}

// UseChannel lets the client reach the printers' files.
func (c *Client) UseChannel(channel *Channel) { c.channel = channel }

func (t *talk) files(ctx context.Context) ([]File, error) {
	heard, err := t.ask(ctx, orderListFiles, "listLocal", map[string]any{"path": "/"})
	if err != nil {
		return nil, err
	}
	var data struct {
		Records []struct {
			Name     string `json:"filename"`
			Size     number `json:"size"`
			IsFolder bool   `json:"is_dir"`
		} `json:"records"`
	}
	if heard.State != "done" || json.Unmarshal(heard.Data, &data) != nil {
		return nil, fmt.Errorf("%w: %s, code %d", errBadFiles, heard.State, heard.Code)
	}
	files := []File{}
	for _, record := range data.Records {
		// The only folder is the maker's own test models.
		if !record.IsFolder && record.Name != "" && !strings.Contains(record.Name, "/") {
			files = append(files, File{Path: "/" + record.Name, Size: int64(record.Size), Kind: KindOf(record.Name)})
		}
	}
	return files, nil
}

func (c *Client) stateOf(ctx context.Context, printerID int64) (State, error) {
	printers, err := c.Status(ctx)
	if err != nil {
		return "", err
	}
	for _, status := range printers {
		if status.PrinterID == printerID {
			return status.State, nil
		}
	}
	return "", ErrNoPrinter
}

func (c *Client) Files(ctx context.Context, printerID int64) ([]File, error) {
	if c.channel == nil {
		return nil, ErrNoChannel
	}
	state, err := c.stateOf(ctx, printerID)
	if err != nil {
		return nil, err
	}
	if state == Offline {
		return nil, ErrOff
	}
	c.files.Lock()
	defer c.files.Unlock()
	opened, err := c.talk(ctx, c.channel, printerID)
	if err != nil {
		return nil, err
	}
	defer opened.conn.Close()
	return opened.files(ctx)
}

// DeleteFiles removes files that the printer itself lists, and only while it is free. It returns how many are gone.
func (c *Client) DeleteFiles(ctx context.Context, printerID int64, paths []string) (int, error) {
	if c.channel == nil {
		return 0, ErrNoChannel
	}
	c.files.Lock()
	defer c.files.Unlock()
	remaining, isChecked := slices.Clone(paths), false
	var err error
	for range mostConnections {
		var present []File
		if present, err = c.deleteSome(ctx, printerID, remaining, isChecked); present != nil {
			isChecked = true
			remaining = slices.DeleteFunc(remaining, func(wanted string) bool {
				return !slices.ContainsFunc(present, func(file File) bool { return file.Path == wanted })
			})
		}
		if err == nil || !errors.Is(err, ErrNoAnswer) || ctx.Err() != nil {
			break
		}
	}
	return len(paths) - len(remaining), err
}

// deleteSome works over one connection. It returns the files still there as far as it knows, or nil if it never saw the list.
// After a lost connection, a file that is no longer listed was deleted, so only the first list has to have them all.
func (c *Client) deleteSome(ctx context.Context, printerID int64, paths []string, mayBeGone bool) ([]File, error) {
	opened, err := c.talk(ctx, c.channel, printerID)
	if err != nil {
		return nil, err
	}
	defer opened.conn.Close()
	present, err := opened.files(ctx)
	if err != nil {
		return nil, err
	}
	for _, wanted := range paths {
		isThere := slices.ContainsFunc(present, func(file File) bool { return file.Path == wanted && file.Kind != Other })
		if !isThere && !mayBeGone {
			return nil, ErrNoFile
		}
	}
	done := 0
	for _, wanted := range paths {
		index := slices.IndexFunc(present, func(file File) bool { return file.Path == wanted })
		if index < 0 {
			continue
		}
		if done%statusCheckEvery == 0 {
			state, err := c.stateOf(ctx, printerID)
			if err != nil {
				return present, err
			}
			if state != Idle {
				return present, ErrNotFree
			}
		}
		heard, err := opened.ask(ctx, orderDeleteFile, "deleteLocal", map[string]any{"filename": strings.TrimPrefix(wanted, "/"), "filetype": anyFileType, "path": "/"})
		if err != nil {
			return present, err
		}
		if heard.State != "success" && heard.State != "done" {
			return present, fmt.Errorf("%w: %s, code %d", errNotGone, heard.State, heard.Code)
		}
		present = slices.Delete(present, index, index+1)
		done++
	}
	return present, nil
}
