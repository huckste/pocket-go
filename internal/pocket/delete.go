package pocket

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/huckstes/pocket-go/internal/bluez"
)

const delACKFrame = RspPrefix + "D"

// Delete removes one recording and verifies its absence with a complete re-list.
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
	before, err := exchangeFiles(ctx, s, date)
	if err != nil {
		return fmt.Errorf("delete %s/%s: %w", date, recording, err)
	}
	if !containsRecording(before, recording) {
		return fmt.Errorf("delete %s/%s: the complete listing of %s does not contain this recording; nothing was sent to the device", date, recording, date)
	}
	// MCU&D has no result field; only the re-list verifies deletion.
	writeErr := s.Write(AppPrefix + "D&" + date + "&" + recording)
	acks := 0
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow), func(f string) bool {
		if f == delACKFrame {
			acks++
			return true
		}
		return false
	}, func() bool { return acks > 0 })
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

func containsRecording(files []Recording, name string) bool {
	for _, f := range files {
		if f.Timestamp == name {
			return true
		}
	}
	return false
}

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
