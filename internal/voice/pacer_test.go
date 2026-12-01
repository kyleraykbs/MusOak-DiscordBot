package voice

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/disgoorg/disgo/voice"
)

// endlessFrames always has a frame, and can be told to make one pull slow: a
// GC pause, a scheduler blip, a slow lock.
type endlessFrames struct {
	pulls   atomic.Int64
	slowAt  int64
	slowFor time.Duration
}

func (p *endlessFrames) ProvideOpusFrame() ([]byte, error) {
	n := p.pulls.Add(1)
	if n == p.slowAt {
		time.Sleep(p.slowFor)
	}
	return []byte{0xAA}, nil
}

func (p *endlessFrames) Close() {}

// writes records when each frame reached the socket.
type writes struct {
	mu sync.Mutex
	at []time.Time
}

func (w *writes) write([]byte) error {
	w.mu.Lock()
	w.at = append(w.at, time.Now())
	w.mu.Unlock()
	return nil
}

func (w *writes) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.at)
}

func noSpeaking(context.Context, voice.SpeakingFlags) error { return nil }

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// runFor runs a sender for d and says how many frames it wrote.
func runFor(t *testing.T, provider voice.OpusFrameProvider, speaking func(context.Context, voice.SpeakingFlags) error, d time.Duration) int {
	t.Helper()
	w := &writes{}
	s := newSteadySender(discardLogger(), provider, w.write, speaking)
	s.Open()
	time.Sleep(d)
	s.Close()
	return w.count()
}

// disgo's sender restarted its clock after any frame 40ms late, so a hiccup
// was audio time lost for good, and the bot fell behind the room until a seek
// - a skip - caught it up. A short hiccup is made up now: a second still holds
// a second of audio.
func TestTheSenderMakesUpForAHiccup(t *testing.T) {
	provider := &endlessFrames{slowAt: 10, slowFor: 150 * time.Millisecond}
	got := runFor(t, provider, noSpeaking, time.Second)
	// 50 frames a second, plus the one sent at the start; the old sender lost
	// the hiccup's seven or so.
	if got < 47 || got > 53 {
		t.Fatalf("wrote %d frames in a second with a 150ms hiccup, want about 50", got)
	}
}

// A stall too long to make up is not chased with a burst: the listeners'
// jitter buffers cannot take seconds of audio at once, so the schedule starts
// over instead.
func TestALongStallIsNotChasedWithABurst(t *testing.T) {
	provider := &endlessFrames{slowAt: 5, slowFor: 600 * time.Millisecond}
	got := runFor(t, provider, noSpeaking, 1500*time.Millisecond)
	// About 900ms of sending is 45 frames; chasing the stall would be 75.
	if got > 60 {
		t.Fatalf("wrote %d frames in 1.5s around a 600ms stall: it burst to catch up", got)
	}
	if got < 38 {
		t.Fatalf("wrote %d frames in 1.5s around a 600ms stall, want about 45", got)
	}
}

// The speaking flag is a websocket write. A gateway that never answers holds
// the start of the audio for speakingFirstWait at most, and then the audio
// flows on its own clock.
func TestAStuckSpeakingFlagHoldsTheAudioOnlyBriefly(t *testing.T) {
	stuck := func(ctx context.Context, _ voice.SpeakingFlags) error {
		<-ctx.Done()
		return ctx.Err()
	}
	got := runFor(t, &endlessFrames{}, stuck, 2*time.Second)
	// One second waiting for the flag, one second of audio.
	if got < 44 || got > 56 {
		t.Fatalf("wrote %d frames in 2s behind a stuck speaking flag, want about 50", got)
	}
}

// Discord wants the speaking flag before the audio it announces: the first
// frame does not leave until the flag has.
func TestTheSpeakingFlagGoesBeforeTheAudio(t *testing.T) {
	var flagAt atomic.Int64
	speaking := func(context.Context, voice.SpeakingFlags) error {
		time.Sleep(50 * time.Millisecond)
		flagAt.CompareAndSwap(0, time.Now().UnixNano())
		return nil
	}
	w := &writes{}
	s := newSteadySender(discardLogger(), &endlessFrames{}, w.write, speaking)
	s.Open()
	time.Sleep(200 * time.Millisecond)
	s.Close()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.at) == 0 || flagAt.Load() == 0 {
		t.Fatalf("frames %d, flag sent %v", len(w.at), flagAt.Load() != 0)
	}
	if w.at[0].UnixNano() < flagAt.Load() {
		t.Fatal("the first frame went before the speaking flag")
	}
}

// scriptedFrames hands out n frames and then nothing.
type scriptedFrames struct{ left atomic.Int64 }

func (p *scriptedFrames) ProvideOpusFrame() ([]byte, error) {
	if p.left.Add(-1) >= 0 {
		return []byte{0xAA}, nil
	}
	return nil, nil
}

func (p *scriptedFrames) Close() {}

// When the audio stops, a few frames of silence go out and the speaking flag is
// dropped, the way Discord asks.
func TestTheSenderTrailsOffIntoSilence(t *testing.T) {
	provider := &scriptedFrames{}
	provider.left.Store(3)
	var mu sync.Mutex
	var flags []voice.SpeakingFlags
	speaking := func(_ context.Context, flag voice.SpeakingFlags) error {
		mu.Lock()
		flags = append(flags, flag)
		mu.Unlock()
		return nil
	}
	got := runFor(t, provider, speaking, 300*time.Millisecond)
	if got != 3+silentFramesAfterAudio {
		t.Errorf("wrote %d frames, want 3 of audio and %d of silence", got, silentFramesAfterAudio)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(flags) != 2 || flags[0] != voice.SpeakingFlagMicrophone || flags[1] != voice.SpeakingFlagNone {
		t.Errorf("speaking flags = %v, want on then off", flags)
	}
}

// Frames held for a DAVE change leave the buffer full, and the watch tick in
// which the hold ended moves few of them: that is not a connection that
// stopped pulling, and restarting the sender for it was a hiccup the moment
// the audio came back.
func TestTheEndOfADaveHoldIsNotAStall(t *testing.T) {
	conn := &fakeConn{}
	var holding atomic.Bool
	holding.Store(true)
	sender := NewConnSender(conn, 60, discardLogger(), func() bool { return holding.Load() }, nil)
	sender.tune(200*time.Millisecond, 100)
	for i := range 60 {
		if err := sender.Send([]byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	first := conn.providerFor()

	// The connection pulls every 20ms throughout; the hold ends 350ms in, so
	// the tick at 400ms has seen only a couple of frames leave.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				_, _ = first.ProvideOpusFrame()
			}
		}
	}()
	time.Sleep(350 * time.Millisecond)
	holding.Store(false)
	time.Sleep(200 * time.Millisecond)

	if conn.providerFor() != first {
		t.Fatal("the sender was restarted as a DAVE hold ended")
	}
}
