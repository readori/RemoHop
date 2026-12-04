package dial

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/readori/RemoHop/internal/auth"
	"github.com/readori/RemoHop/internal/hostd"
)

// totpTestHost runs a host with the two-step check on.
func totpTestHost(t *testing.T) (*hostd.Host, []byte) {
	t.Helper()
	dir := t.TempDir()
	secret, err := auth.NewTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.OpenTOTPStore(dir).Enable(secret); err != nil {
		t.Fatal(err)
	}
	return startHost(t, hostd.Config{Dir: dir}), secret
}

// shortAuthTimeout makes the login's wait on the host short, so that a
// test can take longer than it at a prompt within well under a second.
func shortAuthTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := authTimeout
	authTimeout = d
	t.Cleanup(func() { authTimeout = old })
}

// A person who takes longer than authTimeout to type the code still gets
// in: the deadline that follows the prompt counts from the answer, not
// from the question.
func TestTOTPSlowTypist(t *testing.T) {
	shortAuthTimeout(t, 300*time.Millisecond)
	h, secret := totpTestHost(t)
	asked := 0
	conn, err := Dial(testCtx(t), h.Addr().String(), Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals,
		TOTP: func(context.Context, TOTPRequest) (string, error) {
			asked++
			time.Sleep(900 * time.Millisecond) // three times authTimeout
			return auth.TOTPCode(secret, time.Now()), nil
		}})
	if err != nil {
		t.Fatalf("a code typed after %v: %v", 900*time.Millisecond, err)
	}
	conn.Close()
	if asked != 1 {
		t.Fatalf("asked %d times", asked)
	}
}

// Ctrl+C at the code prompt ends the login in plain words.
func TestTOTPPromptCanceled(t *testing.T) {
	h, _ := totpTestHost(t)
	ctx, cancel := context.WithCancel(testCtx(t))
	_, err := Dial(ctx, h.Addr().String(), Options{Dir: t.TempDir(), Password: h.Password(), Locals: noLocals,
		TOTP: func(ctx context.Context, _ TOTPRequest) (string, error) {
			cancel() // what the interrupt does to the command's context
			<-ctx.Done()
			return "", errors.New("interrupted")
		}})
	if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled") || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("cancelled at the prompt: %v", err)
	}
}
