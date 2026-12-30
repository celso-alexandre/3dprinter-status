package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/celso-alexandre/3dprinter-status/internal/anycubic"
)

func run() error {
	share := flag.String("share", "", "also listen on this address, read-only, such as 192.0.2.10:8377")
	flag.Parse()
	path, err := anycubic.StorePath()
	if err != nil {
		return err
	}
	session, err := anycubic.Load(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status:", err)
	}
	save := func(session anycubic.Session) error { return anycubic.Save(path, session) }
	return serve(anycubic.New(session, save), *share)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "3dprinter-status:", err)
		os.Exit(1)
	}
}
