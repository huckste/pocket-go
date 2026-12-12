//go:build linux

// Command pocket is a Go client for the Pocket AI voice recorder.
//
//	list <MAC> — connect over BlueZ, authenticate with the session key from
//	pocket-libre's config, and print every recording date with its complete
//	file listing. A listing is complete only when its protocol end count
//	matches the distinct rows received; an incomplete answer is an error,
//	never a silently empty or short list.
//
//	download <MAC> <date> <recording> <output> — fetch one recording over
//	BLE and publish it atomically at output. The file commits only after the
//	device's explicit MCU&OFF end marker and an exact retained-byte count;
//	an existing output is never replaced, and a failed or cancelled download
//	leaves no partial file under the final name.
//
//	wifi-download <MAC> <date> <recording> <output> [iface] — fetch one
//	recording over the device's Wi-Fi access point (WiFi firmware V12; iface
//	defaults to wlan0). The host joins the hidden AP only after the device
//	reports it up, the device streams V12-framed MP3 over TCP, and the file
//	commits under the same atomic rules as download.
//
//	delete <MAC> <date> <recording> — remove one recording, proven by a
//	complete re-listing; success prints "deleted <date>/<recording>".
//
//	record <MAC> start|pause|resume|stop — control one recording; prints the
//	verified resulting state (idle/recording/paused) and, for start, the
//	new clip's name.
//
//	state <MAC> — print the recorder's current state
//	(idle/recording/paused).
//
// Protocol findings and design notes: PLAN.md. The transport is internal/bluez;
// the framing and completeness rules are internal/pocket.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/huckstes/pocket-go/internal/pocket"
	"github.com/huckstes/pocket-go/internal/transfer"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "pocket:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	switch {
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
	return errors.New("usage: pocket list <recorder-mac>  |  pocket download <recorder-mac> <date> <recording> <output>  |  pocket wifi-download <recorder-mac> <date> <recording> <output> [iface]  |  pocket delete <recorder-mac> <date> <recording>  |  pocket record <recorder-mac> start|pause|resume|stop  |  pocket state <recorder-mac>  (example: pocket download F4:4C:26:09:7B:03 2026-12-12 20261212084335 clip.mp3)")
}

// printListings mirrors the Python reference's list output: one line per
// recording (date/name, duration, approximate size) and total counts. The
// duration field is the trailing seconds value from MCU&F rows; ~size derives
// from it at 4000 bytes/s (32 kbps CBR).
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

// printDownloadCounts reports the byte accounting of one verified download:
// raw = removed + retained (internal/transfer.Counts). Removed counts the
// device's repeated block/file tails dropped by the assembler's dedup rule.
func printDownloadCounts(output string, c transfer.Counts) {
	fmt.Printf("downloaded %s: raw %d, removed %d, retained %d bytes\n", output, c.Raw, c.Removed, c.Retained)
}
