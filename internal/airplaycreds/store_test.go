package airplaycreds

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	seedHex = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	pkHex   = "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"
)

func creds(id string) string {
	return pkHex + ":" + seedHex + ":" + fmt.Sprintf("%x", id) + ":" + "636c69656e74"
}

func rec(rid, did, addr string, at int) Record {
	return Record{ReceiverID: rid, DeviceID: did, Addr: addr, Name: "TV " + rid,
		Credentials: creds(rid), PairedAt: time.Unix(int64(1_700_000_000+at), 0).UTC()}
}

func TestLookupPrecedence(t *testing.T) {
	stored := []Record{
		rec("R1", "AA:AA", "10.0.0.1:7000", 1),
		rec("R2", "BB:BB", "10.0.0.2:7000", 2),
		rec("R3", "", "10.0.0.3:7000", 3),
		rec("R4", "DD:DD", "10.0.0.3:7000", 4), // newer pairing at reused addr
		// shairport-sync pairs as its deviceid and announces another psi.
		rec("b8:27:eb:52:99:f0", "b8:27:eb:52:99:f0", "10.0.0.5:7000", 5),
	}
	tt := []struct {
		name   string
		key    Key
		wantID string
	}{
		{"receiver id wins over other fields", Key{ReceiverID: "R1", DeviceID: "BB:BB", Addr: "10.0.0.2:7000"}, "R1"},
		{"receiver id case-insensitive", Key{ReceiverID: "r2"}, "R2"},
		{"device id when receiver id unknown to store", Key{DeviceID: "bb:bb"}, "R2"},
		{"addr fallback", Key{Addr: "10.0.0.1:7000"}, "R1"},
		{"addr shared: newest pairing", Key{Addr: "10.0.0.3:7000"}, "R4"},
		{"addr reused by another receiver: no creds", Key{ReceiverID: "R9", Addr: "10.0.0.1:7000"}, ""},
		{"device id with other pairing identity: no creds", Key{ReceiverID: "R9", DeviceID: "AA:AA"}, ""},
		{"addr whose newest record conflicts falls to older match", Key{DeviceID: "CC:CC", Addr: "10.0.0.3:7000"}, "R3"},
		{"receiver pairing as its deviceid: found by deviceid despite its psi",
			Key{ReceiverID: "57c6e3da-870a-4db1-a199-c3c1a9c7bf7b", DeviceID: "B8:27:EB:52:99:F0", Addr: "10.0.0.5:7000"}, "b8:27:eb:52:99:f0"},
		{"another receiver on the host sharing the MAC: no creds",
			Key{ReceiverID: "uxplay-psi", DeviceID: "B8:27:EB:52:99:F0", Addr: "10.0.0.5:7100"}, ""},
		{"receiver pairing as its deviceid: addr alone with a psi is no proof",
			Key{ReceiverID: "57c6e3da-870a-4db1-a199-c3c1a9c7bf7b", Addr: "10.0.0.5:7000"}, ""},
	}
	// Both stores share lookup; persistence is covered per store below.
	s := NewPrefsStore(mapPrefs{}, "")
	for _, r := range stored {
		if err := s.Save(r); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := s.Lookup(tc.key)
			if err != nil {
				t.Fatalf("Lookup: %v", err)
			}
			if tc.wantID == "" {
				if ok {
					t.Fatalf("Lookup(%+v) = %s, want none", tc.key, got.ReceiverID)
				}
				return
			}
			if !ok || got.ReceiverID != tc.wantID || got.Credentials != creds(tc.wantID) {
				t.Fatalf("Lookup(%+v) = %v ok=%v, want %s", tc.key, got, ok, tc.wantID)
			}
		})
	}
}

func TestSaveReplacesSameReceiver(t *testing.T) {
	tt := []struct {
		name  string
		again Record
	}{
		{"re-pair same receiver id", Record{ReceiverID: "R1", Addr: "10.0.0.9:7000", Credentials: "new"}},
		{"receiver reset identity, same device id", Record{ReceiverID: "R1b", DeviceID: "AA:AA", Credentials: "new"}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s := NewFileStore(filepath.Join(t.TempDir(), "p.json"))
			for _, r := range []Record{rec("R1", "AA:AA", "10.0.0.1:7000", 1), rec("R2", "BB:BB", "", 2)} {
				if err := s.Save(r); err != nil {
					t.Fatalf("Save: %v", err)
				}
			}
			if err := s.Save(tc.again); err != nil {
				t.Fatalf("Save: %v", err)
			}
			list, err := s.List()
			if err != nil || len(list) != 2 {
				t.Fatalf("List = %d records, %v; want 2", len(list), err)
			}
			got, ok, _ := s.Lookup(tc.again.Key())
			if !ok || got.Credentials != "new" {
				t.Fatalf("Lookup = %v ok=%v, want new creds", got, ok)
			}
		})
	}
}

func TestSaveRejectsUnusableRecord(t *testing.T) {
	tt := []struct {
		name string
		r    Record
	}{
		{"no credentials", Record{ReceiverID: "R1"}},
		{"no identity", Record{Addr: "10.0.0.1:7000", Credentials: "x"}},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			s := NewFileStore(filepath.Join(t.TempDir(), "p.json"))
			if err := s.Save(tc.r); !errors.Is(err, ErrInvalidRecord) {
				t.Fatalf("Save err = %v, want ErrInvalidRecord", err)
			}
		})
	}
}

// A pairing made by the CLI must reach a running GUI/server without restart.
func TestFileStoreSharedAcrossInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go2tv", fileName)
	a, b := NewFileStore(path), NewFileStore(path)
	if _, ok, err := b.Lookup(Key{ReceiverID: "R1"}); ok || err != nil {
		t.Fatalf("empty store Lookup ok=%v err=%v", ok, err)
	}
	if err := a.Save(rec("R1", "AA:AA", "", 1)); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if _, ok, err := b.Lookup(Key{ReceiverID: "R1"}); !ok || err != nil {
		t.Fatalf("B Lookup after A Save ok=%v err=%v", ok, err)
	}
	if err := b.Save(rec("R2", "BB:BB", "", 2)); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if list, err := a.List(); err != nil || len(list) != 2 {
		t.Fatalf("A List = %d, %v; want both pairings", len(list), err)
	}
	if err := a.Forget("R1"); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if _, ok, _ := b.Lookup(Key{ReceiverID: "R1"}); ok {
		t.Fatalf("B still sees R1 after A Forget")
	}
	if _, ok, _ := b.Lookup(Key{ReceiverID: "R2"}); !ok {
		t.Fatalf("Forget R1 removed R2")
	}
}

// Two processes (GUI and Web UI server child, or CLI -pair) changing the file
// at once must not drop each other's pairings. Separate instances stand in for
// processes: each has its own mutex, so only the file lock serializes them.
func TestFileStoreConcurrentInstancesKeepEveryChange(t *testing.T) {
	tt := []struct {
		name     string
		forgetR0 bool // first writer forgets the pre-existing R0 instead of saving
		want     []string
		gone     string
	}{
		{name: "save and save", want: []string{"R0", "A", "B"}},
		{name: "forget and save", forgetR0: true, want: []string{"B"}, gone: "R0"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			for i := range 30 {
				path := filepath.Join(t.TempDir(), "go2tv", fileName)
				a, b := NewFileStore(path), NewFileStore(path)
				if err := a.Save(rec("R0", "", "", 0)); err != nil {
					t.Fatalf("Save R0: %v", err)
				}
				// Warm b's cache so it holds the pre-race state.
				if _, err := b.List(); err != nil {
					t.Fatalf("List: %v", err)
				}
				errs := make(chan error, 2)
				start := make(chan struct{})
				go func() {
					<-start
					if tc.forgetR0 {
						errs <- a.Forget("R0")
						return
					}
					errs <- a.Save(rec("A", "", "", 1))
				}()
				go func() {
					<-start
					errs <- b.Save(rec("B", "", "", 2))
				}()
				close(start)
				for range 2 {
					if err := <-errs; err != nil {
						t.Fatalf("run %d: %v", i, err)
					}
				}
				fresh := NewFileStore(path)
				for _, id := range tc.want {
					if _, ok, err := fresh.Lookup(Key{ReceiverID: id}); !ok || err != nil {
						t.Fatalf("run %d: %s lost (err %v)", i, id, err)
					}
				}
				if tc.gone != "" {
					if _, ok, _ := fresh.Lookup(Key{ReceiverID: tc.gone}); ok {
						t.Fatalf("run %d: %s survived Forget", i, tc.gone)
					}
				}
			}
		})
	}
}

func TestFileStorePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}
	dir := filepath.Join(t.TempDir(), "go2tv")
	path := filepath.Join(dir, fileName)
	if err := NewFileStore(path).Save(rec("R1", "", "", 1)); err != nil {
		t.Fatalf("Save: %v", err)
	}
	tt := []struct {
		path string
		want os.FileMode
	}{{dir, 0o700}, {path, 0o600}, {path + ".lock", 0o600}}
	for _, tc := range tt {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			fi, err := os.Stat(tc.path)
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if got := fi.Mode().Perm(); got != tc.want {
				t.Fatalf("mode = %o, want %o", got, tc.want)
			}
		})
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("dir has %d entries, want only the store and its lock (temp file leaked)", len(entries))
	}
}

func TestFileStoreCorruptIsPreserved(t *testing.T) {
	tt := []struct {
		name    string
		content string
	}{
		{"bad json", "{\"version\":1,\"pairings\":[{"},
		{"future version", "{\"version\":2,\"pairings\":[]}"},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), fileName)
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			s := NewFileStore(path)
			if _, _, err := s.Lookup(Key{ReceiverID: "R1"}); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("Lookup err = %v, want ErrCorrupt", err)
			}
			if _, err := s.List(); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("List err = %v, want ErrCorrupt", err)
			}
			if err := s.Save(rec("R1", "", "", 1)); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("Save err = %v, want ErrCorrupt", err)
			}
			if err := s.Forget("R1"); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("Forget err = %v, want ErrCorrupt", err)
			}
			got, _ := os.ReadFile(path)
			if string(got) != tc.content {
				t.Fatalf("corrupt file overwritten: %q", got)
			}
			// A repaired file is picked up without a new store.
			if err := os.WriteFile(path, []byte(`{"version":1,"pairings":[]}`), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if err := s.Save(rec("R1", "", "", 1)); err != nil {
				t.Fatalf("Save after repair: %v", err)
			}
		})
	}
}

type mapPrefs map[string]string

func (m mapPrefs) String(k string) string { return m[k] }
func (m mapPrefs) SetString(k, v string)  { m[k] = v }

func TestPrefsStore(t *testing.T) {
	p := mapPrefs{}
	s := NewPrefsStore(p, "")
	want := rec("R1", "AA:AA", "10.0.0.1:7000", 1)
	if err := s.Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// Fresh store over the same prefs = app restart.
	got, ok, err := NewPrefsStore(p, DefaultPrefsKey).Lookup(Key{ReceiverID: "R1"})
	if err != nil || !ok || got != want {
		t.Fatalf("Lookup after restart = %v ok=%v err=%v, want %v", got, ok, err, want)
	}
	if err := s.Forget("R1"); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	if list, err := s.List(); err != nil || len(list) != 0 {
		t.Fatalf("List after Forget = %v, %v", list, err)
	}

	p[DefaultPrefsKey] = "garbage"
	if _, _, err := s.Lookup(Key{ReceiverID: "R1"}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Lookup corrupt err = %v, want ErrCorrupt", err)
	}
	// Re-pairing must recover a corrupt prefs value.
	if err := s.Save(want); err != nil {
		t.Fatalf("Save over corrupt: %v", err)
	}
	if _, ok, err := s.Lookup(Key{ReceiverID: "R1"}); !ok || err != nil {
		t.Fatalf("Lookup after recovery ok=%v err=%v", ok, err)
	}
}

func TestRecordNeverLeaksSeed(t *testing.T) {
	r := rec("R1", "AA:AA", "10.0.0.1:7000", 1)
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("paired", "record", r)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("paired", "record", r)
	outputs := map[string]string{
		"slog": buf.String(),
		"%v":   fmt.Sprintf("%v", r),
		"%#v":  fmt.Sprintf("%#v", r),
	}
	for name, out := range outputs {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(out, seedHex) {
				t.Fatalf("seed leaked: %s", out)
			}
			if !strings.Contains(out, "R1") {
				t.Fatalf("record not logged: %s", out)
			}
		})
	}
}
