package airplay

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"howett.net/plist"
)

// TimeRange is a span of the current item, e.g. where it can be seeked to.
type TimeRange struct{ Start, End time.Duration }

// Empty reports a range that holds no time.
func (r TimeRange) Empty() bool { return r.End <= r.Start }

// Status is the receiver's view of the current item.
type Status struct {
	// ItemID is the play queue uuid of the item this status describes.
	ItemID string
	// State is the receiver's playback state, e.g. "loading", "playing",
	// "paused" or "stopped".
	State string
	// Reason qualifies a stop ("ended" when the item played to its end) or a
	// failure ("unhandledURL", "error", "itemFailedToPlayToEnd", "itemRemoved").
	Reason   string
	Position time.Duration
	// Duration is 0 for live items and for growing playlists.
	Duration time.Duration
	Rate     float64
	// Seekable is the receiver's first seekable range; empty when unknown.
	Seekable TimeRange
	// Started is set once the item was playing. A pause before that does
	// not count: receivers park HDR HLS they cannot start paused, forever.
	Started bool
	// Buffering is set while the receiver says playback may not keep up.
	Buffering bool
	// Live is set for items queued with PlayOptions.Live; an indefinite
	// receiver duration only leaves Duration unknown.
	Live bool
	// Failed is set when the receiver reports the item failed to play.
	Failed bool
	// ErrorCode and ErrorDomain come from the receiver's error event.
	ErrorCode   int
	ErrorDomain string
}

// Ended reports whether playback stopped, for whatever reason.
func (s Status) Ended() bool { return s.State == "stopped" || s.Failed }

// ReceiverError is the error a receiver reported for an item. It comes
// wrapped with ErrCouldNotPlay.
type ReceiverError struct {
	Code   int
	Domain string // may be empty
}

func (e *ReceiverError) Error() string {
	if e.Domain == "" {
		return fmt.Sprintf("receiver error %d", e.Code)
	}
	return fmt.Sprintf("receiver error %d %s", e.Code, e.Domain)
}

// startVerdict is the receiver's answer to a queued item: decided with a nil
// err once it plays, else why it will not.
func (s Status) startVerdict() (decided bool, err error) {
	switch {
	case s.Started:
		return true, nil
	case s.Failed && s.Reason == "unhandledURL":
		return true, ErrCannotFetch
	case s.Failed && s.Reason == "itemRemoved":
		return true, ErrRefused
	case s.Failed && s.ErrorCode != 0:
		return true, fmt.Errorf("%w (%w)", ErrCouldNotPlay, &ReceiverError{Code: s.ErrorCode, Domain: s.ErrorDomain})
	case s.Failed:
		return true, ErrCouldNotPlay
	case s.State == "stopped":
		return true, ErrRefused
	}
	return false, nil
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case uint64:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case bool:
		if n {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// CoreMedia time flags.
const (
	cmValid      = 1
	cmPosInf     = 4
	cmNegInf     = 8
	cmIndefinite = 16
)

// maxCMTime is the longest position or duration taken from a receiver.
const maxCMTime = 30 * 24 * time.Hour

// cmTime encodes d as a CoreMedia time in milliseconds.
func cmTime(d time.Duration) map[string]any {
	return map[string]any{"value": d.Milliseconds(), "timescale": 1000, "flags": cmValid, "epoch": 0}
}

// invalidCMTime is what macOS sends where a time does not apply.
func invalidCMTime() map[string]any {
	return map[string]any{"value": 0, "timescale": 0, "flags": 0, "epoch": 0}
}

// parseCMTime decodes a CoreMedia time dict. Invalid, infinite and
// indefinite times fail, as do negative, NaN and absurdly large ones.
func parseCMTime(v any) (time.Duration, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return 0, false
	}
	flags, _ := number(m["flags"])
	value, okV := number(m["value"])
	scale, okS := number(m["timescale"])
	f := int64(flags)
	if !okV || !okS || scale <= 0 || f&cmValid == 0 || f&(cmPosInf|cmNegInf|cmIndefinite) != 0 {
		return 0, false
	}
	sec := value / scale
	if math.IsNaN(sec) || sec < 0 || sec > maxCMTime.Seconds() {
		return 0, false
	}
	return time.Duration(sec * float64(time.Second)), true
}

// cmTimeUnbounded reports an indefinite or infinite time: a duration still
// loading, a growing playlist or a live stream.
func cmTimeUnbounded(v any) bool {
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	flags, _ := number(m["flags"])
	return int64(flags)&(cmIndefinite|cmPosInf) != 0
}

// firstRange decodes the first {start, duration} entry of a time range list.
func firstRange(v any) (TimeRange, bool) {
	ranges, ok := v.([]any)
	if !ok || len(ranges) == 0 {
		return TimeRange{}, false
	}
	r, ok := ranges[0].(map[string]any)
	if !ok {
		return TimeRange{}, false
	}
	start, okS := parseCMTime(r["start"])
	length, okL := parseCMTime(r["duration"])
	if !okS || !okL {
		return TimeRange{}, false
	}
	return TimeRange{Start: start, End: start + length}, true
}

func (s *Status) fail(reason string) {
	if !s.Failed {
		s.Failed = true
		s.Reason = reason
	}
}

func (s *Status) setState(state string) {
	s.State = strings.ToLower(state)
	if s.State == "playing" {
		s.Started = true
	}
}

// applyInfo merges a playback info dict (event params or playbackInfo
// reply). A status that ended ignores it: receivers report zeros once stopped.
func (s *Status) applyInfo(info map[string]any) {
	if s.Ended() {
		return
	}
	if st, ok := info["playbackState"].(string); ok {
		s.setState(st)
	}
	if r, ok := number(info["rate"]); ok {
		s.Rate = r
	}
	if p, ok := parseCMTime(info["position"]); ok {
		s.Position = p
	}
	// Live comes only from PlayOptions.Live: an indefinite duration also means
	// "still loading" or a growing EVENT playlist, so it only makes it unknown.
	d, ok := parseCMTime(info["duration"])
	switch {
	case s.Live:
		// Endless HTTP streams report bogus multi-hour durations.
		s.Duration = 0
	case ok:
		s.Duration = d
	case cmTimeUnbounded(info["duration"]):
		s.Duration = 0
	}
	if r, ok := firstRange(info["seekableTimeRanges"]); ok {
		s.Seekable = r
	}
	if v, ok := info["playbackLikelyToKeepUp"].(bool); ok {
		s.Buffering = !v
	}
	if e, ok := info["error"]; ok && e != nil {
		s.setError(e)
		s.fail("error")
	}
}

func (s *Status) setError(v any) {
	e, _ := v.(map[string]any)
	if s.ErrorCode != 0 || e == nil {
		return
	}
	if c, ok := number(e["code"]); ok {
		s.ErrorCode = int(c)
	}
	s.ErrorDomain, _ = e["domain"].(string)
}

// applyEvent merges one event already known to concern this item.
func (s *Status) applyEvent(ev map[string]any) {
	typ, _ := ev["type"].(string)
	name, _ := ev["name"].(string)
	if typ == "error" {
		// Keep the code even after an earlier failure (unhandledURL first).
		s.setError(ev["error"])
	}
	if s.Ended() {
		return
	}
	switch typ {
	case "playbackState":
		if params, ok := ev["params"].(map[string]any); ok {
			s.applyInfo(params)
		}
		if name != "" && !s.Ended() {
			s.setState(name)
			s.Reason, _ = ev["reason"].(string)
		}
	case "notification":
		switch name {
		case "itemPlayedToEnd":
			s.State, s.Reason = "stopped", "ended"
		case "itemFailedToPlayToEnd":
			s.fail(name)
		case "itemRemoved":
			if !s.Started {
				s.fail(name)
				break
			}
			s.State, s.Reason = "stopped", "removed"
		case "playbackLikelyToKeepUp":
			if v, ok := ev["value"].(bool); ok {
				s.Buffering = !v
			}
		}
		if p, ok := parseCMTime(ev["position"]); ok {
			s.Position = p
		}
	case "error":
		s.fail("error")
	case "unhandledURL":
		// The receiver asks us to fetch what it could not. Content keys are
		// not our business; once playing, a missed live reload is not fatal.
		if key, _ := nested(ev, "request", "FCUP_Response_IsContentKeyRequest").(bool); key || s.Started {
			return
		}
		s.fail("unhandledURL")
	}
}

// eventItem returns the item uuid an event names; ok is false when it names none.
func eventItem(ev map[string]any) (string, bool) {
	for _, key := range []string{"item", "itemCurrent", "itemBefore"} {
		if id, ok := nested(ev, key, "uuid").(string); ok {
			return id, true
		}
	}
	if id, ok := nested(ev, "params", "item", "uuid").(string); ok {
		return id, true
	}
	if id, ok := ev["uuid"].(string); ok {
		return id, true
	}
	// macOS: itemPlayedToEnd {uuid: {uuid: X}}.
	if id, ok := nested(ev, "uuid", "uuid").(string); ok {
		return id, true
	}
	return "", false
}

func nested(m map[string]any, keys ...string) any {
	var v any = m
	for _, k := range keys {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = mm[k]
	}
	return v
}

// decodeEvent unwraps an event channel body: a bplist whose params.data, when
// present, holds the actual message as a nested bplist.
func decodeEvent(body []byte) (map[string]any, error) {
	var outer map[string]any
	if _, err := plist.Unmarshal(body, &outer); err != nil {
		return nil, fmt.Errorf("decodeEvent: %w", err)
	}
	params, _ := outer["params"].(map[string]any)
	data, ok := params["data"].([]byte)
	if !ok {
		return outer, nil
	}
	var inner map[string]any
	if _, err := plist.Unmarshal(data, &inner); err != nil {
		return nil, fmt.Errorf("decodeEvent: %w", err)
	}
	return inner, nil
}

// serveEvents acknowledges every request the receiver sends on the event
// channel and hands decoded messages to handle. It returns when r fails.
func serveEvents(r io.Reader, w io.Writer, handle func(map[string]any)) error {
	br := bufio.NewReader(r)
	for {
		m, err := readMessage(br)
		if err != nil {
			return fmt.Errorf("serveEvents: %w", err)
		}
		var b bytes.Buffer
		fmt.Fprintf(&b, "%s 200 OK\r\nContent-Length: 0\r\nAudio-Latency: 0\r\n", m.first[2])
		if v := m.headers.Get("Server"); v != "" {
			fmt.Fprintf(&b, "Server: %s\r\n", v)
		}
		if v := m.headers.Get("CSeq"); v != "" {
			fmt.Fprintf(&b, "CSeq: %s\r\n", v)
		}
		b.WriteString("\r\n")
		if _, err := w.Write(b.Bytes()); err != nil {
			return fmt.Errorf("serveEvents: %w", err)
		}
		if len(m.body) == 0 {
			continue
		}
		if ev, err := decodeEvent(m.body); err == nil {
			handle(ev)
		}
	}
}
