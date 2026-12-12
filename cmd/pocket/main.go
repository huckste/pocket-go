//go:build linux

// Command pocket is a Go client for the Pocket AI voice recorder.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/huckstes/pocket-go/internal/pocket"
	"github.com/huckstes/pocket-go/internal/transfer"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "pocket:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	switch {
	case len(args) > 0 && args[0] == "app":
		return runApp(ctx, args[1:])
	case len(args) == 2 && args[0] == "list":
		listings, err := pocket.List(ctx, args[1])
		if err != nil {
			return err
		}
		printListings(listings)
		return nil
	case len(args) == 5 && args[0] == "download":
		counts, err := pocket.Download(ctx, args[1], args[2], args[3], args[4])
		if err != nil {
			return err
		}
		printDownloadCounts(args[4], counts)
		return nil
	case (len(args) == 5 || len(args) == 6) && args[0] == "wifi-download":
		iface := "wlan0"
		if len(args) == 6 {
			iface = args[5]
		}
		n, err := pocket.DownloadWiFi(ctx, args[1], args[2], args[3], args[4], iface)
		if err != nil {
			return err
		}
		fmt.Printf("downloaded %s: %d bytes via Wi-Fi\n", args[4], n)
		return nil
	case len(args) == 4 && args[0] == "delete":
		if err := pocket.Delete(ctx, args[1], args[2], args[3]); err != nil {
			return err
		}
		fmt.Printf("deleted %s/%s\n", args[2], args[3])
		return nil
	case len(args) == 3 && args[0] == "record":
		state, name, err := pocket.ControlRecording(ctx, args[1], args[2])
		if err != nil {
			return err
		}
		if name != "" {
			fmt.Printf("%s: %s\n", pocket.StateName(state), name)
		} else {
			fmt.Println(pocket.StateName(state))
		}
		return nil
	case len(args) == 2 && args[0] == "state":
		state, err := pocket.RecordingState(ctx, args[1])
		if err != nil {
			return err
		}
		fmt.Println(pocket.StateName(state))
		return nil
	}
	return errors.New(`usage:
  pocket app [recorder-mac]
  pocket list <mac>
  pocket download <mac> <date> <recording> <output>
  pocket wifi-download <mac> <date> <recording> <output> [iface]
  pocket state <mac>
  pocket record <mac> start|pause|resume|stop
  pocket delete <mac> <date> <recording>`)
}

func printListings(listings []pocket.DateFiles) {
	total := 0
	for _, l := range listings {
		total += len(l.Files)
	}
	fmt.Printf("%d recording date(s) on device\n", len(listings))
	for _, l := range listings {
		for _, f := range l.Files {
			d := f.DurationS
			if d < 0 {
				d = 0
			}
			fmt.Printf("%s/%s (%dm%02ds, ~%d KB)\n", l.Date, f.Timestamp, d/60, d%60, d*4000/1024)
		}
	}
	fmt.Printf("%d recording(s) total\n", total)
}

func printDownloadCounts(output string, c transfer.Counts) {
	fmt.Printf("downloaded %s: raw %d, removed %d, retained %d bytes\n", output, c.Raw, c.Removed, c.Retained)
}
