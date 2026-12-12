//go:build linux

// Command bleprobe is the minimal offline-only hardware probe for the Pocket AI
// recorder (scope: M0/M1 hardware validation). It performs exactly one
// exchange with the recorder named by its single argument (the device MAC):
// session-key auth (APP&SK&) followed by a battery read (APP&BAT) on the
// shared command+reply characteristic 001120a3, then prints the validated
// reply and the number of BAT frames received. No other protocol commands are
// sent.
//
// Usage:
//
//	bleprobe F4:4C:26:09:7B:03
//
// The session key is read at runtime from pocket-libre's config
// (~/.pocket-libre/config.toml, [device] session_key). It is never printed,
// logged, persisted, or passed to a subprocess; the underlying error of the
// auth write is deliberately suppressed so no error path can quote it.
//
// The BlueZ session (discovery, LE bearer preference, connect, notification
// subscription) is shared with cmd/pocket: internal/bluez + internal/pocket.
// Design notes and protocol findings: PLAN.md §2 and §5.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/huckstes/pocket-go/internal/pocket"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "bleprobe: usage: bleprobe <recorder-mac>  (example: bleprobe F4:4C:26:09:7B:03)")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	pct, replies, err := pocket.Battery(ctx, os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "bleprobe:", err)
		os.Exit(1)
	}
	fmt.Printf("MCU&BAT&%d (%d BAT replies in %s)\n", pct, replies, pocket.ReplyWindow)
}
