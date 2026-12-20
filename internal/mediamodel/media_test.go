package mediamodel

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildQueueItemsDuplicatesStableIDsAndMixedCase(t *testing.T) {
	dir := t.TempDir()
	video := filepath.Join(dir, "Movie.MKv")
	items := BuildQueueItems([]string{video, video, filepath.Join(dir, "ignored.txt")})
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	if items[0].Path() != video || items[1].Path() != video {
		t.Fatalf("duplicate paths not preserved: %q, %q", items[0].Path(), items[1].Path())
	}
	if items[0].MediaKind() != MediaKindVideo {
		t.Fatalf("kind = %q, want video", items[0].MediaKind())
	}
	if items[0].ID() == "" || items[1].ID() == "" || items[0].ID() == items[1].ID() {
		t.Fatalf("IDs not unique: %q, %q", items[0].ID(), items[1].ID())
	}
	queue := NewQueue(items, 0)
	clone := queue.Clone()
	for index, item := range clone.Items() {
		if item.ID() != items[index].ID() {
			t.Fatalf("clone ID %d changed", index)
		}
	}
}

func TestQueueItemDisplayNamesStripBidiControls(t *testing.T) {
	dir := t.TempDir()
	tt := []struct {
		name       string
		item       func() (QueueItem, bool)
		wantPath   string
		wantBase   string
		wantParent string
	}{
		{
			name:       "local file keeps real path",
			item:       func() (QueueItem, bool) { return NewQueueItem(filepath.Join(dir, "a\u202Ekv\u2066m.mp4")) },
			wantPath:   filepath.Join(dir, "a\u202Ekv\u2066m.mp4"),
			wantBase:   "akvm.mp4",
			wantParent: dir,
		},
		{
			name:       "torrent reference",
			item:       func() (QueueItem, bool) { return NewQueueReference("ש\u202Eלום.mkv", "show\u200F", MediaKindVideo) },
			wantBase:   "שלום.mkv",
			wantParent: "show",
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			item, ok := tc.item()
			if !ok {
				t.Fatal("item not built")
			}
			if item.Path() != tc.wantPath || item.BaseName() != tc.wantBase || item.ParentFolder() != tc.wantParent {
				t.Fatalf("item = path %q base %q parent %q, want %q %q %q", item.Path(), item.BaseName(), item.ParentFolder(), tc.wantPath, tc.wantBase, tc.wantParent)
			}
		})
	}
}

func TestExtensionSnapshotsCannotMutateDefaults(t *testing.T) {
	images := ImageExtensions()
	images[0] = ".bad"
	all := AllMediaExtensions()
	all[0] = ".bad"
	subtitles := SubtitleExtensions()
	if want := []string{".srt", ".vtt", ".ass", ".ssa"}; !slices.Equal(subtitles, want) {
		t.Fatalf("subtitle extensions = %v, want %v", subtitles, want)
	}
	subtitles[0] = ".bad"
	if !IsImageExtension(".JPG") || KindForPath("photo.JpEg") != MediaKindImage {
		t.Fatal("image defaults mutated or mixed-case failed")
	}
	if !IsVideoExtension(".MKV") || !IsAudioExtension(".Mp3") {
		t.Fatal("mixed-case membership failed")
	}
	if !IsSRTPath("captions.SrT") || !IsVTTPath("captions.VtT") {
		t.Fatal("subtitle mixed-case membership failed")
	}
	if got := SubtitleExtensions(); !slices.Equal(got, []string{".srt", ".vtt", ".ass", ".ssa"}) {
		t.Fatalf("subtitle defaults mutated: %v", got)
	}
}

func TestSortedMediaPaths(t *testing.T) {
	paths := []string{"/z/02.mp4", "/b/01.mp4", "/a/01.mp4", "/a/01.MP4"}
	got := SortedMediaPaths(paths)
	want := []string{"/a/01.MP4", "/a/01.mp4", "/b/01.mp4", "/z/02.mp4"}
	if !slices.Equal(got, want) {
		t.Fatalf("sorted = %v, want %v", got, want)
	}
	if paths[0] != "/z/02.mp4" {
		t.Fatal("input mutated")
	}
}
