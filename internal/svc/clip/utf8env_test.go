package clip

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"
)

func TestUTF8Env(t *testing.T) {
	for _, c := range []struct {
		in, want []string
	}{
		{[]string{"PATH=/usr/bin"}, []string{"PATH=/usr/bin", "LANG=en_US.UTF-8"}},
		{[]string{"LANG=C", "PATH=/bin"}, []string{"LANG=en_US.UTF-8", "PATH=/bin"}},
		{[]string{"LANG=zh_CN.UTF-8"}, []string{"LANG=zh_CN.UTF-8"}},
		{[]string{"LANG=en_US.utf8", "LC_ALL=C"}, []string{"LANG=en_US.utf8", "LC_ALL=en_US.UTF-8"}},
		{[]string{"LC_CTYPE=POSIX", "LC_ALL="}, []string{"LC_CTYPE=en_US.UTF-8", "LC_ALL=", "LANG=en_US.UTF-8"}},
		{[]string{"LC_CTYPE=UTF-8"}, []string{"LC_CTYPE=UTF-8", "LANG=en_US.UTF-8"}},
	} {
		if got := utf8Env(c.in); !slices.Equal(got, c.want) {
			t.Errorf("utf8Env(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// On a Mac, text with Chinese characters goes through the pasteboard even
// when the host's environment has no locale (as under launchd). It puts
// back the text the pasteboard held before, or empties it.
func TestMacBoardNonASCIIWithoutLocale(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS pasteboard")
	}
	if _, err := exec.LookPath("pbcopy"); err != nil {
		t.Skip("pbcopy not found")
	}
	for _, k := range []string{"LANG", "LC_ALL", "LC_CTYPE"} {
		if v, ok := os.LookupEnv(k); ok {
			t.Setenv(k, v) // restored after the test
			os.Unsetenv(k)
		}
	}
	ctx := context.Background()
	b := newMacBoard()
	before, berr := b.Read(ctx)
	if berr != nil && !errors.Is(berr, ErrEmpty) {
		t.Skipf("no pasteboard here: %v", berr)
	}
	defer func() {
		if berr == nil && before.Kind == KindText {
			b.Write(ctx, before)
			return
		}
		// It was empty (or held something else, which a text test cannot
		// put back): leave no test text behind.
		exec.Command("pbcopy").Run()
	}()
	const text = "RemoHop 剪贴板测试 你好"
	if err := b.Write(ctx, Content{Kind: KindText, Data: []byte(text)}); err != nil {
		t.Fatal(err)
	}
	got, err := b.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Data) != text {
		t.Fatalf("read %q, want %q", got.Data, text)
	}
}
