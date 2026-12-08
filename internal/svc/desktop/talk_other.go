//go:build !linux && !darwin && !windows

package desktop

import (
	"context"
	"fmt"
	"runtime"
)

func platformTalkOutput(context.Context, string, TalkOptions) (talkOutput, error) {
	return talkOutput{}, fmt.Errorf("talking to the host is not supported on %s hosts", runtime.GOOS)
}
