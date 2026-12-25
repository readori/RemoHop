package desktop

import (
	"fmt"
	"os"
	"strconv"
)

// How Windows hosts ask ffmpeg's ddagrab (Desktop Duplication) for frames.
// The graph is built here, for every system, so that the tests can run it
// through a real ffmpeg on a made-up source where there is no Windows.

// ddaPollRate is how many times a second ddagrab asks Windows for the next
// frame.
//
// ddagrab waits for the next desktop frame for up to half of its frame
// period, in whole milliseconds (vsrc_ddagrab.c: time_timeout; 8 ms at 60
// frames a second, 2 ms at 250, and not at all from 667 up), and Windows
// holds the lock of the D3D11 device for the whole of that wait. Whatever
// takes the captured frames works on that same device and waits with it:
// the video processor and the encoder of the GPU chain, and the download of
// the default chain. They then take frames slower than the screen makes
// them, and ffmpeg queues what they have not taken yet, eight frames in
// front of each of its threads.
//
// Measured on a PC with Intel UHD graphics, 1920x1080 at 60 frames a
// second, h264_qsv behind the GPU chain, the host run by the user: asked
// once a frame the session got 39 to 54 frames a second, 200 to 350 ms
// after they were captured, and lowered its frame rate after five seconds
// without getting any nearer. Asked 250 times a second it got all 60, still
// 260 ms late: sixteen frames, two full queues. Asked 1000 times a second,
// 60 frames a second after about 20 ms. Leaving the GPU chain changed
// nothing (35 to 39 frames a second, 275 ms): the download needs the same
// lock.
//
// The price is one cheap call into Windows per poll, and a full-frame copy
// in video memory for every update of the mouse pointer that falls between
// two of the session's frames (ddagrab copies the desktop for a
// pointer-only update too).
const ddaPollRate = 1000

// ddaPoll is how many times a second ddagrab asks for a frame in a session
// of fps frames a second, or 0 where it asks once a frame, as hosts did
// before. REMOHOP_WIN_DDA_POLL=0 turns the polling off (any rate that is
// not above the session's does); another rate up to 1000 is taken as it
// is, to measure with.
func ddaPoll(fps int) int {
	hz := ddaPollRate
	if v, err := strconv.Atoi(os.Getenv("REMOHOP_WIN_DDA_POLL")); err == nil && v <= 1000 {
		hz = v
	}
	if hz <= fps {
		return 0
	}
	return hz
}

// ddagrabGraph is the lavfi graph that captures output idx at fps frames a
// second, with the mouse pointer (mouse 1) or without (0).
func ddagrabGraph(idx, fps, mouse int) string {
	hz := ddaPoll(fps)
	if hz == 0 {
		return fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=%d", idx, fps, mouse)
	}
	return fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=%d,%s", idx, hz, mouse, pollPick(fps))
}

// pollPick is the rest of the graph behind a ddagrab that is asked more
// often than the session wants frames: of the polls that fall into one
// frame period it passes the first, as soon as the next poll is there, and
// drops the others. The stream it gives says fps frames a second, which is
// where Quick Sync's video processor and the hardware encoders take the
// frame rate from that their rate control goes by (a select filter in its
// place leaves the stream saying 1000).
//
// The fps filter alone would pick frames too, but two things about it are
// wrong for a live screen. It passes the last poll of a frame period, and
// only once a poll of the next period has come: where ffmpeg's sleeps are
// as coarse as the Windows timer (15.6 ms) the polls come in bursts, and
// that last poll is a burst old by then. And it fills every gap in the
// timestamps with copies of the frame before the gap, all at once.
// ddagrab leaves such a gap whenever ffmpeg did not ask it for frames for
// a while, which is when its queues were full (an encoder that was still
// starting, a PC busy with something else): the copies then go behind
// queues that are full already, old pictures that the session has to
// encode and send before it is back at the present.
//
// So setpts renumbers the polls first. The first poll of a frame period
// gets the next whole frame number, however much time has passed since the
// one before, and every later poll of that period the number after it. To
// the fps filter the first poll then is a frame of its own, the next poll
// says that its time is over, and no number is ever left out: it has
// nothing to copy. Nobody reads these timestamps afterwards: the demuxer
// stamps the frames with the wall clock as they leave the graph
// (ddagrabInput). It does so in the stream's time base, which the fps
// filter makes one frame period, so settb puts the microseconds back:
// without it every capture time would be rounded to a whole frame period.
func pollPick(fps int) string {
	return fmt.Sprintf("setpts='if(isnan(PREV_INT)+gt(floor(T*%[1]d),floor(PREV_INT*%[1]d)),st(0,ld(0)+1),ld(0)+1)/(%[1]d*TB)',fps=%[1]d,settb=AVTB", fps)
}
