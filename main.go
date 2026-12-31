package main

import (
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

func run() error {
	share := flag.String("share", "", "also listen on this address, read-only, such as 192.0.2.10:8377")
	var watcherAddress netip.Addr
	flag.Func("camera-for", "also let the computer at this IP address open the cameras, such as 192.0.2.20", func(text string) (err error) {
		watcherAddress, err = netip.ParseAddr(text)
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
	return serve(anycubic.New(session, store.save), past, cameras, *share, watcherAddress)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status:", err)
		os.Exit(1)
	}
}
