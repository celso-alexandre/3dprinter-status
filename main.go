package main

import (
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

func parseWatchers(text string) ([]netip.Addr, error) {
	var watchers []netip.Addr
	for part := range strings.SplitSeq(text, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		address, err := netip.ParseAddr(part)
		if err != nil {
			return nil, err
		}
		watchers = append(watchers, address.Unmap())
	}
	return watchers, nil
}

func run() error {
	share := flag.String("share", "", "also listen on this address, read-only, such as 192.0.2.10:8377")
	var watchers []netip.Addr
	flag.Func("camera-for", "also let the computers at these IP addresses open the cameras, such as 192.0.2.20,192.0.2.21", func(text string) (err error) {
		watchers, err = parseWatchers(text)
		return err
	})
	flag.Parse()
	folder, err := anycubic.StoreFolder()
	if err != nil {
		return err
	}
	past, err := openHistory(filepath.Join(folder, "history.db"))
	if err != nil {
		return fmt.Errorf("history.db: %w", err)
	}
	secret, err := openKey(filepath.Join(folder, "key"))
	if err != nil {
		return err
	}
	store, session, err := openSession(past.db, secret, filepath.Join(folder, "session.json"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status:", err)
	}
	cameras, err := openCameraList(past.db, secret)
	if err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status: RTSP cameras are off:", err)
	}
	bambus, err := openBambuList(past.db, secret)
	if err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status: Bambu Lab printers are off:", err)
	}
	cloud := anycubic.New(session, store.save)
	if channel, err := anycubic.LoadChannel(filepath.Join(folder, "anycubic-channel.pem")); err == nil {
		cloud.UseChannel(channel)
	} else {
		fmt.Fprintln(os.Stderr, "3dprinter-status: files on Anycubic printers are off:", err)
	}
	return serve(cloud, past, cameras, bambus, *share, watchers)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status:", err)
		os.Exit(1)
	}
}
