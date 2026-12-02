package desktop

import (
	"slices"
	"testing"
)

func TestHubOrphans(t *testing.T) {
	ps := `    1     0 /sbin/launchd
14722     1 /Applications/RemoHop.app/Contents/Resources/ffmpeg -hide_banner -nostdin -f avfoundation -i 3:none -an -vf scale=1920:1080 -fps_mode passthrough -metadata comment=remohop-capture-hub -f rawvideo pipe:1
14800 12928 /Applications/RemoHop.app/Contents/Resources/ffmpeg -hide_banner -f avfoundation -metadata comment=remohop-capture-hub -f rawvideo pipe:1
15001     1 /opt/homebrew/bin/ffmpeg -f avfoundation -i 1 out.mp4
`
	if got := hubOrphans(ps); !slices.Equal(got, []int{14722}) {
		t.Fatalf("hubOrphans = %v, want [14722]: only a marked capture whose host is gone", got)
	}
	if got := hubOrphans(""); len(got) != 0 {
		t.Fatalf("hubOrphans of nothing = %v", got)
	}
}
