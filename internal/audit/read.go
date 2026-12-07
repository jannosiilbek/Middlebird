package audit

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

// Query filters Read. Zero values filter nothing.
type Query struct {
	Clients    []string
	Tools      []string
	Outcomes   []string
	Transports []string
	// Run keeps the calls of one agent run.
	Run string
	// After and Before bound the entry time.
	After, Before time.Time
	Limit         int
	// Cursor is the next_cursor of the previous page.
	Cursor string
}

func (q Query) match(e Entry) bool {
	in := func(vs []string, v string) bool { return len(vs) == 0 || slices.Contains(vs, v) }
	return in(q.Clients, e.Client) && in(q.Tools, e.Tool) && in(q.Outcomes, e.Outcome) && in(q.Transports, e.Transport) &&
		(q.Run == "" || e.Run == q.Run) && (q.After.IsZero() || e.Time.After(q.After)) && (q.Before.IsZero() || e.Time.Before(q.Before))
}

// ErrBadCursor is returned for a cursor Read did not hand out.
var ErrBadCursor = errors.New("invalid cursor")

// afterSlack is how far before Query.After Read keeps reading. Entries
// are written in completion order, so once one completed this long before
// After, every older line did too; the slack covers lock waits and clock
// steps.
const afterSlack = time.Minute

// readChunk is how much of the file Read reads at a time, from the end.
const readChunk = 64 << 10

// Read returns entries of the audit log in dataDir matching q, newest
// first, and the cursor of the next page ("" at the start of the log). It
// reads the file backwards, so recent pages are cheap however long the log
// is; an entry being written while Read runs is skipped until the next
// call.
func Read(dataDir string, q Query) ([]Entry, string, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	f, err := os.Open(filepath.Join(dataDir, FileName)) // #nosec G304 -- dataDir comes from local config
	if errors.Is(err, os.ErrNotExist) {
		return []Entry{}, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = f.Close() }()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, "", err
	}
	if q.Cursor != "" {
		c, err := strconv.ParseInt(q.Cursor, 36, 64)
		if err != nil || c < 0 || c > end {
			return nil, "", ErrBadCursor
		}
		end = c
	}
	out := []Entry{}
	// pos is where the unread part of the file ends; tail holds the start
	// of a line whose beginning lies before pos.
	pos, tail := end, []byte(nil)
	buf := make([]byte, readChunk)
	for pos > 0 {
		n := min(int64(readChunk), pos)
		pos -= n
		if _, err := f.ReadAt(buf[:n], pos); err != nil && !errors.Is(err, io.EOF) {
			return nil, "", err
		}
		data := append(slices.Clone(buf[:n]), tail...)
		// Lines wholly inside data, last first; the first part may be cut.
		for {
			i := bytes.LastIndexByte(bytes.TrimRight(data, "\n"), '\n')
			if i < 0 && pos > 0 {
				break
			}
			line := bytes.TrimSpace(data[i+1:])
			lineStart := pos + int64(i+1)
			data = data[:max(i, 0)]
			if len(line) > 0 {
				var e Entry
				if json.Unmarshal(line, &e) == nil {
					if !q.After.IsZero() && e.Time.Add(time.Duration(e.DurationMS)*time.Millisecond).Before(q.After.Add(-afterSlack)) {
						return out, "", nil
					}
					if q.match(e) {
						out = append(out, e)
						if len(out) == limit {
							return out, strconv.FormatInt(lineStart, 36), nil
						}
					}
				}
			}
			if i < 0 {
				break
			}
		}
		tail = data
	}
	return out, "", nil
}
