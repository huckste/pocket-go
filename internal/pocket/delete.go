package pocket

// Delete slice (PLAN.md §1.3, M1): remove exactly one recording and prove the
// outcome from complete listings, never from the delete reply.
//
// The device answers APP&D&<date>&<recording> with a bare MCU&D that carries
// no status field, so the ack cannot distinguish success from failure, and a
// write error cannot prove the command was not delivered. Deletion is
// irreversible, so the recorder's listing is the only evidence: a complete
// listing of the date must contain the exact recording before anything is
// sent, and a complete re-listing afterwards must show it gone. The delete
// write is sent exactly once — never retried — and absence is never inferred
// from fuzzy matching, an incomplete listing, or a recursive/batch command.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/huckstes/pocket-go/internal/bluez"
)

// delACKFrame is the delete ack: a bare MCU&D with no status field. It must
// be matched exactly — MCU&DIRS&… and MCU&DIRS_SUM&… rows share the MCU&D
// prefix and are foreign to this exchange.
const delACKFrame = RspPrefix + "D"

// Delete removes one recording (the exact listing name, never a fuzzy match)
// from the device and returns nil only when a complete re-listing of the date
// proves the recording is gone. A complete pre-listing that does not contain
// the recording is a clear error and sends nothing; after the single delete
// write, "verified still present" and "unable to verify" are distinct errors.
func Delete(ctx context.Context, mac, date, recording string) error {
	if !isSafeID(date) {
		return fmt.Errorf("unsafe recording date %q", date)
	}
	if !isSafeID(recording) {
		return fmt.Errorf("unsafe recording name %q", recording)
	}
	key, err := LoadSessionKey()
	if err != nil {
		return err
	}
	s, err := bluez.Open(ctx, mac)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := authenticate(ctx, s, key); err != nil {
		return err
	}
	// Gate the delete on evidence: the date's listing must be complete
	// (exchangeFiles rejects incomplete answers) and contain this exact
	// recording. An absent recording is a clear error, never a silent success.
	before, err := exchangeFiles(ctx, s, date)
	if err != nil {
		return fmt.Errorf("delete %s/%s: %w", date, recording, err)
	}
	if !containsRecording(before, recording) {
		return fmt.Errorf("delete %s/%s: the complete listing of %s does not contain this recording; nothing was sent to the device", date, recording, date)
	}
	// Exactly one delete write, never retried. Its D-Bus error and the bare
	// ack are diagnostics only: the re-listing below decides the outcome.
	writeErr := s.Write(AppPrefix + "D&" + date + "&" + recording)
	acks := 0
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow), func(f string) bool {
		if f == delACKFrame {
			acks++
			return true
		}
		return false // foreign frames (DIRS, STE, …) are ignored, not counted
	}, func() bool { return acks > 0 })
	// Proof of absence: a complete re-listing of the date must not contain the
	// recording. The ack/write outcome does not change this decision.
	after, err := exchangeFiles(ctx, s, date)
	diag := deleteDiag(writeErr, acks)
	if err != nil {
		return fmt.Errorf("delete %s/%s: one delete command was issued%s, but the verification re-listing is incomplete (%v) — absence could not be proven; the recording may or may not be gone", date, recording, diag, err)
	}
	if containsRecording(after, recording) {
		return fmt.Errorf("delete %s/%s: the complete re-listing still shows the recording%s — the delete did not take effect", date, recording, diag)
	}
	return nil
}

// containsRecording reports whether the exact recording name is listed. Exact
// match only: deletion is irreversible, so a near miss must never count.
func containsRecording(files []Recording, name string) bool {
	for _, f := range files {
		if f.Timestamp == name {
			return true
		}
	}
	return false
}

// deleteDiag describes the ambiguous delete outcome for error messages: the
// write error and whether the bare ack arrived within ReplyWindow. Empty when
// both look nominal. Never contains the session key.
func deleteDiag(writeErr error, acks int) string {
	var parts []string
	if writeErr != nil {
		parts = append(parts, "write error: "+writeErr.Error())
	}
	if acks == 0 {
		parts = append(parts, "no bare "+delACKFrame+" ack within "+ReplyWindow.String())
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}
