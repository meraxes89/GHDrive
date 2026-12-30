package progress

import (
	"strings"
	"testing"
	"time"
)

func TestRenderFrame_PureResponsiveWidths(t *testing.T) {
	view := FrameView{
		Snap: Snapshot{
			Phase:      "upload",
			BytesDone:  512 << 10,
			BytesTotal: 1 << 20,
			FilesDone:  1,
			FilesTotal: 2,
		},
		Items: []ActiveItem{
			{Label: "photos/2026/vacation/very-long-filename.jpg", BytesDone: 256 << 10, BytesTotal: 512 << 10, RateBPS: 64 << 10},
		},
		Percent:       50,
		PercentKnown:  true,
		Fraction:      0.5,
		SpeedBPS:      128 << 10,
		ETA:           4 * time.Second,
		ETAKnown:      true,
		Elapsed:       4 * time.Second,
		MaxActiveRows: 4,
		UTF8:          true,
		Color:         false,
		VerbosityName: "notice",
	}

	narrow := renderFrame(view, 32, 10)
	if len(narrow) != 1 || !strings.Contains(narrow[0], "50%") {
		t.Fatalf("expected single-line frame for 32 cols, got %q", narrow)
	}

	compact := renderFrame(view, 60, 12)
	if len(compact) < 3 {
		t.Fatalf("expected compact multi-line frame for 60 cols, got %d lines", len(compact))
	}

	wide := renderFrame(view, 100, 20)
	if len(wide) < 5 {
		t.Fatalf("expected full frame for 100 cols, got %d lines", len(wide))
	}
	joined := strings.Join(wide, "\n")
	if !strings.Contains(joined, "Transferred:") || !strings.Contains(joined, "Transferring:") {
		t.Fatalf("wide frame missing expected labels:\n%s", joined)
	}
}
