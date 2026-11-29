package ffmpeg

// Build is one ffmpeg build RemoHop may download: an archive at a fixed,
// versioned address whose SHA-256 is pinned here. The archive is checked
// against the pin before anything in it is read, and only the ffmpeg
// program is taken from it.
type Build struct {
	// Version is ffmpeg's version, as people read it.
	Version string
	// Source names who builds it, for people (the status and the UI).
	Source string
	// License is the build's licence: all of these are GPL builds, as
	// they include libx264 (see the package comment).
	License string
	// URLs are mirrors of the same file, tried in order; each must be
	// HTTPS.
	URLs []string
	// SHA256 is the archive's hash, in hex.
	SHA256 string
	// Size is the archive's size in bytes.
	Size int64
	// Member is the path of the program in the archive (a zip file).
	Member string
	// MemberSize is the program's size in bytes once extracted.
	MemberSize int64
}

// SizeMB is the download's size in megabytes (10^6 bytes), rounded.
func (b Build) SizeMB() int { return int((b.Size + 500_000) / 1_000_000) }

// builds are the pinned builds, by GOOS/GOARCH. Linux has none: its
// distributions package ffmpeg.
//
// To move to a newer build: pick a release (never a "latest" link: the file
// behind it changes), download it, check its hash against the one its
// publisher lists, put both here, and run the real-download test
// (REMOHOP_FFMPEG_DOWNLOAD_TEST=1 go test -run TestPinnedBuilds
// ./internal/ffmpeg), which checks every entry. Martin Riedl keeps every
// release build (back to 2022). BtbN keeps a month's last build for about
// two years, so both Windows entries need moving within that time.
//
// A user's copy that RemoHop downloaded from an earlier pin is replaced by
// the desktop app and the quick support window when they start
// (Installer.Upgrade), and the Windows service's copy at the next
// administrator step (Plan.Refresh).
var builds = map[string]Build{
	// BtbN's FFmpeg-Builds, the 9.0 release branch from the dated build of
	// 31 October 2026 (the same build as Windows arm64): libx264, libx265,
	// SVT-AV1, libaom, libopus, OpenH264 and every hardware encoder ffmpeg
	// has for Windows (NVENC, AMF, Quick Sync through libvpl, Media
	// Foundation), with ddagrab, gdigrab and dshow. It is built with
	// libzmq, which screen sharing needs to ask the running encoder for a
	// key frame (internal/svc/desktop, keyforce.go); without it every key
	// frame a viewer asks for restarts the encoder. Gyan's "essentials"
	// build, pinned here before, has no libzmq.
	"windows/amd64": {
		Version: "9.0.2",
		Source:  "BtbN/FFmpeg-Builds (autobuild-2026-10-31-12-59)",
		License: "GPL-3.0",
		URLs: []string{
			"https://github.com/BtbN/FFmpeg-Builds/releases/download/autobuild-2026-10-31-12-59/ffmpeg-n9.0.2-39-g7adfbe40dc-win64-gpl-9.0.zip",
		},
		SHA256:     "693f3e224bc184b40524a62ca47526cfebaf2504414021b92fe75f677ad868b9",
		Size:       195110184,
		Member:     "ffmpeg-n9.0.2-39-g7adfbe40dc-win64-gpl-9.0/bin/ffmpeg.exe",
		MemberSize: 165984256,
	},
	// BtbN's FFmpeg-Builds, the 9.0 release branch from the dated build of
	// 31 October 2026: libx264, SVT-AV1, libopus, OpenH264, AMF and Media
	// Foundation. The only well-known Windows arm64 build.
	"windows/arm64": {
		Version: "9.0.2",
		Source:  "BtbN/FFmpeg-Builds (autobuild-2026-10-31-12-59)",
		License: "GPL-3.0",
		URLs: []string{
			"https://github.com/BtbN/FFmpeg-Builds/releases/download/autobuild-2026-10-31-12-59/ffmpeg-n9.0.2-39-g7adfbe40dc-winarm64-gpl-9.0.zip",
		},
		SHA256:     "8b3c394762f26716ccef03ac1b7ac76430759080e1255aa9bc01d74db590bcb5",
		Size:       136603040,
		Member:     "ffmpeg-n9.0.2-39-g7adfbe40dc-winarm64-gpl-9.0/bin/ffmpeg.exe",
		MemberSize: 95170560,
	},
	// Martin Riedl's release builds (ffmpeg.martin-riedl.de): static,
	// signed with an Apple Developer ID, macOS 12 or newer. VideoToolbox,
	// libx264, SVT-AV1, libaom and libopus.
	"darwin/arm64": {
		Version: "9.1",
		Source:  "ffmpeg.martin-riedl.de (release build)",
		License: "GPL-3.0",
		URLs: []string{
			"https://ffmpeg.martin-riedl.de/download/macos/arm64/1795207104_9.1/ffmpeg.zip",
		},
		SHA256:     "1f66e9a690a7f1c9e60b012379f8869c11818d1797f45b21dbb2f2564ba61ae1",
		Size:       28623086,
		Member:     "ffmpeg",
		MemberSize: 66848272,
	},
	"darwin/amd64": {
		Version: "9.1",
		Source:  "ffmpeg.martin-riedl.de (release build)",
		License: "GPL-3.0",
		URLs: []string{
			"https://ffmpeg.martin-riedl.de/download/macos/amd64/1795212433_9.1/ffmpeg.zip",
		},
		SHA256:     "35b3d82cccc2c1d644d49d15f5e57eb913a08ef68f798042c90eecec62c51f1e",
		Size:       34064287,
		Member:     "ffmpeg",
		MemberSize: 95329264,
	},
}

// BuildFor is the pinned build for goos/goarch, if there is one.
func BuildFor(goos, goarch string) (Build, bool) {
	b, ok := builds[goos+"/"+goarch]
	return b, ok
}
