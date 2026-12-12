package pocket

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/huckstes/pocket-go/internal/bluez"
)

const (
	recStart  = "start"
	recPause  = "pause"
	recResume = "resume"
	recStop   = "stop"
)

const (
	recSTEPrefix = RspPrefix + "STE&"
	recUSBPrefix = RspPrefix + "USB&"
	recSTAPrefix = RspPrefix + "STA&"
)

type recPlan struct {
	name      string // normalised action word
	cmd       string // APP command body written exactly once
	expected  int    // post-action MCU&STE state the outcome must verify
	legalFrom []int  // pre-action states the action is legal from
	usbOff    bool   // start additionally requires USB mass storage mode off
}

func recPlanFor(action string) (recPlan, error) {
	switch action {
	case recStart:
		return recPlan{name: recStart, cmd: "STA", expected: 1, legalFrom: []int{0}, usbOff: true}, nil
	case recPause:
		return recPlan{name: recPause, cmd: "PAU", expected: 2, legalFrom: []int{1}}, nil
	case recResume:
		return recPlan{name: recResume, cmd: "RESU", expected: 1, legalFrom: []int{2}}, nil
	case recStop:
		return recPlan{name: recStop, cmd: "STO", expected: 0, legalFrom: []int{1, 2}}, nil
	}
	return recPlan{}, fmt.Errorf("unknown recording action %q: want start, pause, resume, or stop", action)
}

func (p recPlan) allows(state int) bool {
	for _, s := range p.legalFrom {
		if s == state {
			return true
		}
	}
	return false
}

// ControlRecording returns the verified state after an action, plus the new clip ID on start.
func ControlRecording(ctx context.Context, mac, action string) (int, string, error) {
	plan, err := recPlanFor(strings.ToLower(strings.TrimSpace(action)))
	if err != nil {
		return 0, "", err
	}
	s, err := recOpen(ctx, mac)
	if err != nil {
		return 0, "", err
	}
	defer s.Close()

	pre, err := queryState(ctx, s)
	if err != nil {
		return 0, "", fmt.Errorf("cannot %s: %w", plan.name, err)
	}
	if plan.name == recStop && pre == 0 {
		return 0, "", nil // already idle: no-op success, nothing is sent
	}
	if !plan.allows(pre) {
		return 0, "", fmt.Errorf("cannot %s: the device is %s (MCU&STE&%d)", plan.name, StateName(pre), pre)
	}
	if plan.usbOff {
		usb, err := recQueryUSB(ctx, s)
		if err != nil {
			return 0, "", fmt.Errorf("cannot start: %w", err)
		}
		if usb != 0 {
			return 0, "", fmt.Errorf("cannot start: USB mass storage mode is on (MCU&USB&%d); turn it off before recording", usb)
		}
	}

	// A failed write can still have reached the recorder. Verify before returning.
	writeErr := s.Write(AppPrefix + plan.cmd)
	ack, name := recAckWindow(ctx, s, plan)

	post, postErr := queryState(ctx, s)
	if postErr == nil && post == plan.expected {
		return plan.expected, name, nil
	}
	return 0, "", recUnverified(plan, writeErr, ack, post, postErr)
}

// RecordingState queries the recorder: 0 idle, 1 recording, 2 paused.
func RecordingState(ctx context.Context, mac string) (int, error) {
	s, err := recOpen(ctx, mac)
	if err != nil {
		return 0, err
	}
	defer s.Close()
	return queryState(ctx, s)
}

func recOpen(ctx context.Context, mac string) (*bluez.Session, error) {
	key, err := LoadSessionKey()
	if err != nil {
		return nil, err
	}
	s, err := bluez.Open(ctx, mac)
	if err != nil {
		return nil, err
	}
	if err := authenticate(ctx, s, key); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func queryState(ctx context.Context, s *bluez.Session) (int, error) {
	if err := s.Write(AppPrefix + "STE"); err != nil {
		return 0, fmt.Errorf("write APP&STE: %w", err)
	}
	var (
		state    int
		known    bool
		conflict bool
	)
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			n, ok := recSTEState(f)
			if !ok {
				return false
			}
			if !known {
				state, known = n, true
			} else if state != n {
				conflict = true
			}
			return false // STE frames feed the state, not an output list
		},
		func() bool { return known })
	if !known {
		return 0, fmt.Errorf("no MCU&STE&<state> reply within %s — the device state could not be verified", ReplyWindow)
	}
	if conflict {
		return 0, errors.New("conflicting MCU&STE states within one reply window — the device state could not be verified")
	}
	return state, nil
}

func recQueryUSB(ctx context.Context, s *bluez.Session) (int, error) {
	if err := s.Write(AppPrefix + "GET&USB"); err != nil {
		return 0, fmt.Errorf("write APP&GET&USB: %w", err)
	}
	var (
		mode     int
		known    bool
		conflict bool
	)
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			v, ok := strings.CutPrefix(f, recUSBPrefix)
			if !ok || !allDigits(v) {
				return false
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				return false
			}
			if !known {
				mode, known = n, true
			} else if mode != n {
				conflict = true
			}
			return false // USB frames feed the guard, not an output list
		},
		func() bool { return known })
	if !known {
		return 0, fmt.Errorf("no MCU&USB&<0|1> reply within %s — USB mass storage mode could not be verified", ReplyWindow)
	}
	if conflict {
		return 0, errors.New("conflicting MCU&USB replies within one reply window — USB mass storage mode could not be verified")
	}
	return mode, nil
}

func recAckWindow(ctx context.Context, s *bluez.Session, plan recPlan) (bool, string) {
	var (
		ack  bool
		name string
	)
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			switch {
			case plan.name == recStart && strings.HasPrefix(f, recSTAPrefix):
				ack = true
				if n := f[len(recSTAPrefix):]; name == "" && isSafeID(n) {
					name = n
				}
			case f == RspPrefix+plan.cmd:
				ack = true
			}
			return false // ack frames feed the diagnostics, not an output list
		},
		func() bool { return ack })
	return ack, name
}

func recUnverified(plan recPlan, writeErr error, ack bool, post int, queryErr error) error {
	var facts []string
	if writeErr != nil {
		facts = append(facts, "write error: "+writeErr.Error())
	}
	if !ack {
		facts = append(facts, "no "+recAckName(plan)+" within "+ReplyWindow.String())
	}
	if queryErr != nil {
		facts = append(facts, "state verification failed: "+queryErr.Error())
	} else {
		facts = append(facts, fmt.Sprintf("device state is %s (MCU&STE&%d)", StateName(post), post))
	}
	return fmt.Errorf("%s outcome unverified: the %s command was written exactly once and was not resent (%s); expected state %d — re-check the device state before acting again",
		plan.name, plan.cmd, strings.Join(facts, "; "), plan.expected)
}

func recAckName(plan recPlan) string {
	if plan.name == recStart {
		return recSTAPrefix + "<name>"
	}
	return RspPrefix + plan.cmd
}

func recSTEState(f string) (int, bool) {
	v, ok := strings.CutPrefix(f, recSTEPrefix)
	if !ok || !allDigits(v) {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, false
	}
	return n, true
}

// StateName formats a recorder state for display.
func StateName(state int) string {
	switch state {
	case 0:
		return "idle"
	case 1:
		return "recording"
	case 2:
		return "paused"
	default:
		return fmt.Sprintf("state %d", state)
	}
}
