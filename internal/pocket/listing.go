package pocket

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Recording is one file row from a LIST answer:
// MCU&F&<date>&<name>&<duration_s>. Dates and timestamps are opaque
// identifiers (never parsed as dates; see PLAN.md §1.3), validated only as
// safe path components because they become directory names on disk.
type Recording struct {
	Date      string
	Timestamp string
	DurationS int // recording length in SECONDS, from the LIST response
}

// DateFiles is one recording date with its complete file listing.
type DateFiles struct {
	Date  string
	Files []Recording
}

const (
	dirsPrefix    = RspPrefix + "DIRS&"
	dirsSumPrefix = RspPrefix + "DIRS_SUM&"
	filePrefix    = RspPrefix + "F&"
	listPrefix    = RspPrefix + "LIST&"
)

// isSafeID mirrors pocket-libre's check: a value is safe as a single
// filesystem path component. The device is not trusted input.
func isSafeID(v string) bool {
	if v == "" || v == "." || v == ".." {
		return false
	}
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

func allDigits(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// dirParser enforces the LIST_DIRS completeness rule: exact duplicate rows
// and end markers are ignored; the answer is complete only when the announced
// MCU&DIRS_SUM count matches the distinct row count. A missing or conflicting
// count, or a row mismatch, is a rejection — never a silently short list.
type dirParser struct {
	order     []string // distinct row values, first-seen order
	seen      map[string]bool
	announced int    // -1 until a well-formed DIRS_SUM arrives
	reject    string // non-empty once the answer is rejected
}

func newDirParser() *dirParser {
	return &dirParser{seen: map[string]bool{}, announced: -1}
}

// keep classifies one frame, feeding parser state. It reports whether the
// frame belongs to this exchange.
func (p *dirParser) keep(f string) bool {
	switch {
	case strings.HasPrefix(f, dirsSumPrefix):
		v := f[len(dirsSumPrefix):]
		if !allDigits(v) {
			p.rejectCount()
			return true
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			p.rejectCount()
			return true
		}
		if p.announced >= 0 && n != p.announced {
			p.rejectCount()
		}
		p.announced = n
		return true
	case strings.HasPrefix(f, dirsPrefix):
		v := f[len(dirsPrefix):]
		if v == "" || p.seen[v] {
			return true // malformed row: skipped, not counted (mirrors Python)
		}
		p.seen[v] = true
		p.order = append(p.order, v)
		return true
	}
	return false
}

func (p *dirParser) rejectCount() {
	if p.reject == "" {
		p.reject = "conflicting MCU&DIRS_SUM counts"
	}
}

// done reports whether the exchange can stop: the completion condition is the
// announced end count matching the distinct rows; a rejection also ends it.
func (p *dirParser) done() bool {
	if p.reject != "" {
		return true
	}
	return p.announced >= 0 && len(p.order) == p.announced
}

// result returns the safe date identifiers, in device order, or the reason
// the answer was rejected/incomplete.
func (p *dirParser) result() ([]string, error) {
	if p.reject != "" {
		return nil, errors.New(p.reject)
	}
	if p.announced < 0 {
		return nil, errors.New("no MCU&DIRS_SUM end count")
	}
	if len(p.order) != p.announced {
		return nil, fmt.Errorf("announced %d date(s), received %d distinct row(s)", p.announced, len(p.order))
	}
	// Unsafe identifiers stay counted towards completeness (a bad name cannot
	// make a date's listing incomplete for good) but are withheld from output.
	dates := make([]string, 0, len(p.order))
	for _, v := range p.order {
		if isSafeID(v) {
			dates = append(dates, v)
		}
	}
	return dates, nil
}

// fileListParser enforces the LIST completeness rule: exact duplicate rows and
// end markers are ignored; the answer is complete only when the announced
// MCU&LIST&<count> matches the distinct well-formed row count. Conflicting
// rows (same date+name, different duration) or counts are rejected — an
// incomplete listing is an error, never empty.
type fileListParser struct {
	order     []string       // distinct date+name keys, first-seen order
	durations map[string]int // key -> duration seconds
	announced int            // -1 until a well-formed LIST&<count> arrives
	reject    string         // non-empty once the answer is rejected
}

func newFileListParser() *fileListParser {
	return &fileListParser{durations: map[string]int{}, announced: -1}
}

func (p *fileListParser) keep(f string) bool {
	switch {
	case strings.HasPrefix(f, listPrefix):
		v := f[len(listPrefix):]
		if !allDigits(v) {
			p.rejectCount()
			return true
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			p.rejectCount()
			return true
		}
		if p.announced >= 0 && n != p.announced {
			p.rejectCount()
		}
		p.announced = n
		return true
	case strings.HasPrefix(f, filePrefix):
		// MCU&F&<date>&<name>&<duration_s> — the trailing field is the
		// duration in seconds (PLAN.md §1.3, issue #4), not a byte count.
		parts := strings.Split(f, "&")
		if len(parts) < 5 {
			return true // malformed row: skipped, not counted (mirrors Python)
		}
		date, name := parts[2], parts[3]
		key := date + "\x00" + name
		duration := 0
		if allDigits(parts[4]) {
			duration, _ = strconv.Atoi(parts[4])
		}
		if prev, ok := p.durations[key]; ok {
			if prev != duration {
				if p.reject == "" {
					p.reject = "conflicting file rows (same date+name, different duration)"
				}
			}
			return true // exact duplicate row: ignored
		}
		p.durations[key] = duration
		p.order = append(p.order, key)
		return true
	}
	return false
}

func (p *fileListParser) rejectCount() {
	if p.reject == "" {
		p.reject = "conflicting MCU&LIST& end counts"
	}
}

func (p *fileListParser) done() bool {
	if p.reject != "" {
		return true
	}
	return p.announced >= 0 && len(p.order) == p.announced
}

func (p *fileListParser) result() ([]Recording, error) {
	if p.reject != "" {
		return nil, errors.New(p.reject)
	}
	if p.announced < 0 {
		return nil, errors.New("no MCU&LIST& end count")
	}
	if len(p.order) != p.announced {
		return nil, fmt.Errorf("announced %d file(s), received %d distinct row(s)", p.announced, len(p.order))
	}
	out := make([]Recording, 0, len(p.order))
	for _, key := range p.order {
		date, name, _ := strings.Cut(key, "\x00")
		if !isSafeID(date) || !isSafeID(name) {
			continue // counted towards completeness, withheld from output
		}
		out = append(out, Recording{Date: date, Timestamp: name, DurationS: p.durations[key]})
	}
	return out, nil
}
