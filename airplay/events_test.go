package airplay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

// loadLGScenarios reads event sequences recorded from an LG C2; "ITEM" stands
// for the queued item's uuid.
func loadLGScenarios(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("testdata/lg_c2_events.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var f struct {
		Scenarios map[string]json.RawMessage `json:"scenarios"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	return f.Scenarios
}

func TestLGEventScenarios(t *testing.T) {
	scenarios := loadLGScenarios(t)
	tt := []struct {
		scenario string
		wantErr  error
		check    func(t *testing.T, st Status)
	}{
		{
			scenario: "file_plays_to_end",
			check: func(t *testing.T, st Status) {
				if !st.Ended() || st.Failed || st.Reason != "ended" {
					t.Fatalf("not reported as played to end: %+v", st)
				}
				// Replies after the stop carry zeros; the last real values stay.
				if st.Duration != 24275*time.Millisecond || st.Position == 0 {
					t.Fatalf("stop replies clobbered the status: %+v", st)
				}
			},
		},
		{
			scenario: "hls_plays",
			check: func(t *testing.T, st Status) {
				if st.State != "playing" || st.Ended() || st.Buffering {
					t.Fatalf("not playing: %+v", st)
				}
				if st.Seekable != (TimeRange{End: 118815 * time.Millisecond}) || st.Position != 4754*time.Millisecond {
					t.Fatalf("playback info not applied: %+v", st)
				}
			},
		},
		{
			scenario: "refused",
			wantErr:  ErrCannotFetch,
			check: func(t *testing.T, st Status) {
				if !st.Failed || st.Reason != "unhandledURL" || st.ErrorCode != -60009 {
					t.Fatalf("refusal not reported: %+v", st)
				}
			},
		},
	}
	for _, tc := range tt {
		t.Run(tc.scenario, func(t *testing.T) {
			s, _ := testSession(t, Options{StartTimeout: time.Second}, nil)
			if err := s.Play(context.Background(), "http://10.0.0.2:3500/media", PlayOptions{}); err != nil {
				t.Fatalf("Play: %v", err)
			}
			raw := bytes.ReplaceAll(scenarios[tc.scenario], []byte(`"ITEM"`), []byte(`"`+s.Status().ItemID+`"`))
			var events []map[string]any
			if err := json.Unmarshal(raw, &events); err != nil || len(events) == 0 {
				t.Fatalf("scenario %s: %v", tc.scenario, err)
			}
			// Through the wire: bplist encoding, acks, decoding.
			var in, out bytes.Buffer
			for i, ev := range events {
				in.Write(eventRequest(t, string(rune('0'+i%10)), jsonInts(ev).(map[string]any)))
			}
			_ = serveEvents(&in, &out, s.handleEvent)
			if got := strings.Count(out.String(), " 200 OK\r\n"); got != len(events) {
				t.Fatalf("acked %d of %d events", got, len(events))
			}
			if err := s.WaitStarted(context.Background()); !errors.Is(err, tc.wantErr) {
				t.Fatalf("WaitStarted = %v, want %v", err, tc.wantErr)
			}
			tc.check(t, s.Status())
		})
	}
}

// jsonInts turns integral JSON numbers into int64, as bplists carry them.
func jsonInts(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = jsonInts(e)
		}
	case []any:
		for i, e := range x {
			x[i] = jsonInts(e)
		}
	case float64:
		if x == math.Trunc(x) {
			return int64(x)
		}
	}
	return v
}

func TestParseCMTime(t *testing.T) {
	tm := func(value any, scale any, flags int) map[string]any {
		return map[string]any{"value": value, "timescale": scale, "flags": flags, "epoch": 0}
	}
	tt := []struct {
		name string
		in   any
		want time.Duration
		ok   bool
	}{
		{"valid ms", tm(int64(12250), int64(1000), 1), 12250 * time.Millisecond, true},
		{"valid ns uint", tm(uint64(1_500_000_000), uint64(1_000_000_000), 1), 1500 * time.Millisecond, true},
		{"invalid flag", tm(int64(1000), int64(1000), 0), 0, false},
		{"positive infinity", tm(int64(0), int64(0), 1|4), 0, false},
		{"negative infinity", tm(int64(0), int64(0), 1|8), 0, false},
		{"indefinite", tm(int64(0), int64(0), 1|16), 0, false},
		{"zero timescale", tm(int64(5), int64(0), 1), 0, false},
		{"negative", tm(int64(-1000), int64(1000), 1), 0, false},
		{"NaN", tm(math.NaN(), 1.0, 1), 0, false},
		{"over 30 days", tm(int64(31*24*3600), int64(1), 1), 0, false},
		{"not a dict", "12", 0, false},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseCMTime(tc.in)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("parseCMTime = %s, %t; want %s, %t", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestUnboundedDurationIsNotLive(t *testing.T) {
	indefinite := map[string]any{"value": int64(0), "timescale": int64(0), "flags": int64(17), "epoch": int64(0)}
	finite := func(d time.Duration) map[string]any {
		return map[string]any{"value": d.Milliseconds(), "timescale": int64(1000), "flags": int64(1), "epoch": int64(0)}
	}
	tt := []struct {
		name         string
		forcedLive   bool
		infos        []map[string]any
		wantLive     bool
		wantDuration time.Duration
		wantSeekEnd  time.Duration
	}{
		{
			name:         "growing playlist then finished",
			infos:        []map[string]any{{"playbackState": "playing", "duration": indefinite}, {"duration": finite(10 * time.Minute), "seekableTimeRanges": []any{map[string]any{"start": finite(0), "duration": finite(10 * time.Minute)}}}},
			wantDuration: 10 * time.Minute, wantSeekEnd: 10 * time.Minute,
		},
		{
			name:  "known duration then indefinite",
			infos: []map[string]any{{"duration": finite(time.Minute)}, {"duration": indefinite}},
		},
		{
			name:  "indefinite only",
			infos: []map[string]any{{"playbackState": "playing", "duration": indefinite}},
		},
		{
			name: "forced live ignores bogus duration", forcedLive: true,
			infos:    []map[string]any{{"playbackState": "playing", "duration": finite(18 * time.Hour)}},
			wantLive: true,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			st := Status{Live: tc.forcedLive}
			for _, info := range tc.infos {
				st.applyInfo(info)
			}
			if st.Live != tc.wantLive || st.Duration != tc.wantDuration || st.Seekable.End != tc.wantSeekEnd {
				t.Fatalf("got live=%t duration=%s seekable end=%s; want %t, %s, %s", st.Live, st.Duration, st.Seekable.End, tc.wantLive, tc.wantDuration, tc.wantSeekEnd)
			}
		})
	}
}
