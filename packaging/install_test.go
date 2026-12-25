//go:build unix

// Package packaging_test checks the install script.
package packaging_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Without curl the script asks wget where /releases/latest leads. GNU
// Wget prints the header and then a line of its own that ends with
// " [following]"; the script took that for part of the version and found
// no release.
func TestInstallFindsTheLatestReleaseWithWget(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for name, answer := range map[string]string{
		"GNU Wget": `  HTTP/1.1 302 Found
  Location: https://github.com/o/r/releases/tag/v9.8.7
Location: https://github.com/o/r/releases/tag/v9.8.7 [following]
0 redirections exceeded.`,
		"the header alone": "  HTTP/1.1 302 Found\r\n  Location: https://github.com/o/r/releases/tag/v9.8.7\r",
	} {
		t.Run(name, func(t *testing.T) {
			// The script's tools and a stand-in for wget, and no curl.
			bin := t.TempDir()
			for _, tool := range []string{"sed", "tr", "tail", "uname", "id", "mktemp", "rm", "cut", "sha256sum", "shasum"} {
				if p, err := exec.LookPath(tool); err == nil {
					if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := os.WriteFile(filepath.Join(bin, "answer"), []byte(answer+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// It answers the question about the redirect and serves nothing.
			wget := "#!" + sh + "\ncase \" $* \" in *\" --spider \"*) while IFS= read -r l; do printf '%s\\n' \"$l\" >&2; done <'" +
				filepath.Join(bin, "answer") + "'; exit 8 ;; esac\nexit 4\n"
			if err := os.WriteFile(filepath.Join(bin, "wget"), []byte(wget), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(sh, "install.sh", "--repo", "o/r", "--bindir", t.TempDir())
			cmd.Env = []string{"PATH=" + bin, "HOME=" + t.TempDir()}
			out, _ := cmd.CombinedOutput()
			// The download fails; what counts is the release it asked for.
			if !strings.Contains(string(out), "https://github.com/o/r/releases/download/v9.8.7") {
				t.Fatalf("the script did not find the release:\n%s", out)
			}
		})
	}
}
