package pocket

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Recording is a listed file. Date and Timestamp are opaque recorder IDs.
type Recording struct {
	Date      string
	Timestamp string
	DurationS int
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

// Completeness requires the end count to match the number of distinct rows.
type dirParser struct {
	order     []string // distinct row values, first-seen order
	seen      map[string]bool
	announced int // -1 until a well-formed DIRS_SUM arrives
	reject    string
}

func newDirParser() *dirParser {
	return &dirParser{seen: map[string]bool{}, announced: -1}
}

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
			return true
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

func (p *dirParser) done() bool {
	if p.reject != "" {
		return true
	}
	return p.announced >= 0 && len(p.order) == p.announced
}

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
	// Count unsafe rows towards completeness, but never return them as paths.
	dates := make([]string, 0, len(p.order))
	for _, v := range p.order {
		if isSafeID(v) {
			dates = append(dates, v)
		}
	}
	return dates, nil
}

type fileListParser struct {
	order     []string       // distinct date+name keys, first-seen order
	durations map[string]int // key -> duration seconds
	announced int            // -1 until a well-formed LIST&<count> arrives
	reject    string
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
		parts := strings.Split(f, "&")
		if len(parts) < 5 {
			return true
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
			return true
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
