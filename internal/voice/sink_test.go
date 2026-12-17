package voice

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kyleraykbs/MusOak-DiscordBot/internal/config"
	"github.com/kyleraykbs/MusOak/pkg/client"
)

// fakeSender records what the sink hands over.
type fakeSender struct {
	mu         sync.Mutex
	packets    int
	frames     [][]byte
	speaking   bool
	drainCount int
}

func (f *fakeSender) Send(packet []byte) error {
	f.record(packet)
	return nil
}

// record is the one place a frame is counted, so a fake that counts differently
// (a reporting sender) still counts in the same place.
func (f *fakeSender) record(packet []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.packets++
	f.frames = append(f.frames, append([]byte(nil), packet...))
}

func (f *fakeSender) Speaking(on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.speaking = on
	return nil
}

func (f *fakeSender) Drain() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drainCount++
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.packets
}

func (f *fakeSender) recorded() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.frames...)
}

func (f *fakeSender) drains() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.drainCount
}

func (f *fakeSender) isSpeaking() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.speaking
}

// writeFixturePages writes the packet groups as the pages of ONE Ogg stream
// and returns their paths, so a fake ffmpeg can emit them on a schedule. The
// first page opens with the two headers every Ogg/Opus stream has — the codec
// descriptor and the comment block — because the sink drops a stream's first
// two packets and a fixture without them is not a stream ffmpeg could have
// produced.
func writeFixturePages(t *testing.T, groups [][][]byte) []string {
	t.Helper()
	withHeaders := make([][][]byte, len(groups))
	copy(withHeaders, groups)
	withHeaders[0] = append([][]byte{[]byte("OpusHead"), []byte("OpusTags")}, withHeaders[0]...)
	return writePages(t, withHeaders)
}

// writeFixtureStreams writes each group as a stream of its own — headers and
// all — for tests whose fake ffmpeg is run more than once: every run is a new
// stream, and every stream has its headers.
func writeFixtureStreams(t *testing.T, streams ...[][]byte) []string {
	t.Helper()
	var paths []string
	for i, stream := range streams {
		group := append([][]byte{[]byte("OpusHead"), []byte("OpusTags")}, stream...)
		paths = append(paths, writePages(t, [][][]byte{group})...)
		_ = i
	}
	return paths
}

// writePages writes one file per group, no headers added.
func writePages(t *testing.T, groups [][][]byte) []string {
	t.Helper()
	dir := t.TempDir()
	var paths []string
	for i, group := range groups {
		path := filepath.Join(dir, "page"+string(rune('0'+i))+".ogg")
		if err := os.WriteFile(path, buildPage(group, i > 0 && false), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	return paths
}

// writeScript writes an executable stand-in for ffmpeg that follows the
// given commands ("cat <file>", "sleep <seconds>").
func writeScript(t *testing.T, commands ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-ffmpeg")
	body := "#!/bin/sh\n" + strings.Join(commands, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func sinkFor(t *testing.T, script string) (*Sink, *fakeSender) {
	t.Helper()
	sender := &fakeSender{}
	return NewSink(script, sender, nil), sender
}

// The encoder's own default is the bot's: a zero volume means "play at the
// default", and there are two copies of that number because the encoder cannot
// import the config. They must not drift apart.
func TestTheEncoderDefaultIsTheConfigs(t *testing.T) {
	if DefaultVolume != config.DefaultVolume {
		t.Errorf("voice default volume = %v, config default = %v", DefaultVolume, config.DefaultVolume)
	}
}

func TestFFmpegArgsVolume(t *testing.T) {
	// Music is mastered hot: the default takes an eighth off, and the config
	// can say otherwise.
	if args := ffmpegArgs("/f", 0, 0, 0); !strings.Contains(strings.Join(args, " "), "-af volume=0.125,alimiter=level=disabled:limit=0.891") {
		t.Errorf("default volume missing: %v", args)
	}
	if args := ffmpegArgs("/f", 0, 0, 0.4); !strings.Contains(strings.Join(args, " "), "-af volume=0.400,alimiter=level=disabled:limit=0.891") {
		t.Errorf("configured volume missing: %v", args)
	}
}

func TestFFmpegArgsBitrateFollowsTheChannel(t *testing.T) {
	// The channel's own bitrate is what Discord caps the audio at, so it is
	// what the encoder targets; zero falls back to the default, and Discord's
	// ceiling is never exceeded.
	cases := []struct {
		kbps int
		want string
	}{
		{0, "-b:a 192k"},
		{128, "-b:a 128k"},
		{256, "-b:a 256k"},
		{512, "-b:a 256k"},
	}
	for _, tc := range cases {
		args := ffmpegArgs("/cache/x.opus", 0, tc.kbps, 0)
		if joined := strings.Join(args, " "); !strings.Contains(joined, tc.want) {
			t.Errorf("bitrate %d: %s, want %s", tc.kbps, joined, tc.want)
		}
	}
}

func TestFFmpegArgsSeekAndFormat(t *testing.T) {
	args := ffmpegArgs("/cache/x.opus", 91_500, 0, 0)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "-ss 91.500") {
		t.Errorf("no input seek at the position: %s", joined)
	}
	// -ss must be an input option, before -i.
	ss, in := indexOf(args, "-ss"), indexOf(args, "-i")
	if ss < 0 || in < 0 || ss > in {
		t.Errorf("-ss must come before -i: %s", joined)
	}
	for _, want := range []string{"-ar 48000", "-ac 2", "-frame_duration 20", "-f opus", "pipe:1", "-application audio", "-page_duration 100000"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %s", want, joined)
		}
	}
	if strings.Contains(joined, "-ss") && strings.Contains(joined, "0.000") {
		// Position zero is not worth a seek flag.
		t.Errorf("zero position should not add -ss: %s", joined)
	}
	if args := ffmpegArgs("p", 0, 0, 0); indexOf(args, "-ss") != -1 {
		t.Errorf("position 0 produced a seek: %v", args)
	}
}

func indexOf(args []string, want string) int {
	for i, a := range args {
		if a == want {
			return i
		}
	}
	return -1
}

// reportingSender is a fake that counts pulls the way a real connection does:
// monotonically, across runs.
type reportingSender struct {
	fakeSender

	mu     sync.Mutex
	played int64
}

func (r *reportingSender) Send(packet []byte) error {
	r.record(packet)
	return nil
}

func (r *reportingSender) PlayedFrames() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.played
}

func (r *reportingSender) pull(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.played += int64(n)
}

// A sender that counts pulls counts them for the whole connection, and a
// position belongs to one run: a second track must not inherit the first
// track's frames as if they were its own, which is a position minutes ahead of
// the room and a seek every beat.
func TestPositionIsPerRunNotPerConnection(t *testing.T) {
	pages := writeFixturePages(t, [][][]byte{{[]byte("one"), []byte("two")}})
	script := writeScript(t, "cat "+pages[0])
	sender := &reportingSender{}
	sink := NewSink(script, sender, nil)

	if err := sink.Play(context.Background(), client.SinkTrack{Path: "a.opus", PositionMs: 1_000}); err != nil {
		t.Fatalf("first Play: %v", err)
	}
	sender.pull(2)
	pos, _ := sink.PositionMs(context.Background())
	if want := int64(1_000 + 2*frameMs); pos != want {
		t.Fatalf("first run position = %d, want %d", pos, want)
	}

	// The connection has played plenty; the next run starts where it is told.
	if err := sink.Play(context.Background(), client.SinkTrack{Path: "b.opus", PositionMs: 30_000}); err != nil {
		t.Fatalf("second Play: %v", err)
	}
	pos, _ = sink.PositionMs(context.Background())
	if pos != 30_000 {
		t.Fatalf("second run position = %d, want 30000 (the first run's frames are not its own)", pos)
	}
}

func TestPlayStreamsTheWholeFileAndReportsPosition(t *testing.T) {
	pages := writeFixturePages(t, [][][]byte{
		{[]byte("one"), []byte("two"), []byte("three")},
	})
	script := writeScript(t, "cat "+pages[0])
	sink, sender := sinkFor(t, script)

	err := sink.Play(context.Background(), client.SinkTrack{Path: "ignored.opus", PositionMs: 1_000})
	if err != nil {
		t.Fatalf("Play: %v", err)
	}
	if sender.count() != 3 {
		t.Errorf("packets sent = %d, want 3", sender.count())
	}
	pos, _ := sink.PositionMs(context.Background())
	if want := int64(1_000 + 3*frameMs); pos != want {
		t.Errorf("position = %d, want %d", pos, want)
	}
	if !sender.isSpeaking() {
		t.Error("the sink stopped speaking on a clean end")
	}
}

func TestPauseFreezesThePositionAndResumeCarriesOn(t *testing.T) {
	pages := writeFixturePages(t, [][][]byte{
		{[]byte("first")},
		{[]byte("second"), []byte("third")},
	})
	script := writeScript(t, "cat "+pages[0], "sleep 1", "cat "+pages[1])
	sink, sender := sinkFor(t, script)

	done := make(chan error, 1)
	go func() {
		done <- sink.Play(context.Background(), client.SinkTrack{Path: "ignored.opus", PositionMs: 500})
	}()

	waitFor(t, 5*time.Second, "the first packet", func() bool { return sender.count() >= 1 })
	if err := sink.Pause(context.Background()); err != nil {
		t.Fatal(err)
	}
	pausedAt, _ := sink.PositionMs(context.Background())

	// The fake ffmpeg writes page two during its sleep; nothing may be sent
	// and the position may not move while parked.
	time.Sleep(400 * time.Millisecond)
	if got := sender.count(); got != 1 {
		t.Errorf("packets sent while paused = %d, want 1", got)
	}
	if pos, _ := sink.PositionMs(context.Background()); pos != pausedAt {
		t.Errorf("position moved while paused: %d -> %d", pausedAt, pos)
	}

	if err := sink.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Play after resume: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the file never finished after resume")
	}
	if sender.count() != 3 {
		t.Errorf("packets sent = %d, want 3", sender.count())
	}
}

func TestSeekRelaunchesAtTheNewPosition(t *testing.T) {
	pages := writeFixturePages(t, [][][]byte{
		{[]byte("first")},
		{[]byte("second"), []byte("third")},
	})
	script := writeScript(t, "cat "+pages[0], "sleep 2", "cat "+pages[1])
	sink, sender := sinkFor(t, script)

	done := make(chan error, 1)
	go func() {
		done <- sink.Play(context.Background(), client.SinkTrack{Path: "ignored.opus", PositionMs: 0})
	}()

	waitFor(t, 5*time.Second, "the first packet", func() bool { return sender.count() >= 1 })
	if err := sink.Seek(context.Background(), 5_000); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the play to finish", func() bool {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Play after seek: %v", err)
			}
			return true
		default:
			return false
		}
	})

	// The relaunch starts at 5s; the full second run then plays out.
	pos, _ := sink.PositionMs(context.Background())
	if want := int64(5_000 + 3*frameMs); pos != want {
		t.Errorf("position after seek = %d, want %d", pos, want)
	}
}

// A seek moves where the audio is, so the frames played before it are not this
// run's. The connection's count is rebased at the drain that drops them; without
// that the position reads the whole run-time ahead of the audio, and the room's
// own drift correction — which compares that number with the room's — sees a
// disagreement too large to be one, stops correcting, and leaves the audio where
// the seek put it until the track changes.
func TestASeekRebasesThePositionOnTheNewRun(t *testing.T) {
	pages := writeFixturePages(t, [][][]byte{
		{[]byte("first")},
		{[]byte("second"), []byte("third")},
	})
	script := writeScript(t, "cat "+pages[0], "sleep 2", "cat "+pages[1])

	sender := &reportingSender{}
	sink := NewSink(script, sender, nil)

	done := make(chan error, 1)
	go func() {
		done <- sink.Play(context.Background(), client.SinkTrack{Path: "ignored.opus", PositionMs: 0})
	}()
	waitFor(t, 5*time.Second, "the first packet", func() bool { return sender.count() >= 1 })

	// The connection has been playing this run for two minutes.
	sender.pull(6_000)
	pos, _ := sink.PositionMs(context.Background())
	if want := int64(6_000 * frameMs); pos != want {
		t.Fatalf("position before the seek = %d, want %d", pos, want)
	}

	if err := sink.Seek(context.Background(), 30_000); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the seek's run to take over", func() bool {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Play after seek: %v", err)
			}
			return true
		default:
			return false
		}
	})

	// Only the new run's frames count from here.
	sender.pull(2)
	pos, _ = sink.PositionMs(context.Background())
	if want := int64(30_000 + 2*frameMs); pos != want {
		t.Fatalf("position after the seek = %d, want %d (the frames of the position being left are not this run's)", pos, want)
	}
}

// A seek to where the audio already is is not worth a kill, a relaunch, a drain
// and the refill behind them: that is a hiccup heard for a position nobody is
// leaving.
func TestASeekToWhereTheAudioIsDoesNothing(t *testing.T) {
	pages := writeFixturePages(t, [][][]byte{{[]byte("first")}})
	script := writeScript(t, "cat "+pages[0], "sleep 30")
	sink, sender := sinkFor(t, script)

	done := make(chan error, 1)
	go func() {
		done <- sink.Play(context.Background(), client.SinkTrack{Path: "ignored.opus", PositionMs: 1_000})
	}()
	waitFor(t, 5*time.Second, "the first packet", func() bool { return sender.count() >= 1 })

	pos, _ := sink.PositionMs(context.Background())
	if err := sink.Seek(context.Background(), pos); err != nil {
		t.Fatal(err)
	}
	// A relaunch is not instant, so give one the time it would take: a kill, a
	// fresh run, the drain that drops the old position's frames and the refill
	// behind it.
	time.Sleep(500 * time.Millisecond)
	if got := sender.drains(); got != 0 {
		t.Errorf("a seek to the current position drained the buffer (%d drains)", got)
	}
	if got := sender.count(); got != 1 {
		t.Errorf("a seek to the current position sent %d packets, want 1", got)
	}

	sink.Stop(context.Background())
	<-done
}

func TestStopEndsPlaybackPromptly(t *testing.T) {
	pages := writeFixturePages(t, [][][]byte{{[]byte("first")}})
	script := writeScript(t, "cat "+pages[0], "sleep 30")
	sink, sender := sinkFor(t, script)

	done := make(chan error, 1)
	go func() {
		done <- sink.Play(context.Background(), client.SinkTrack{Path: "ignored.opus", PositionMs: 0})
	}()
	waitFor(t, 5*time.Second, "the first packet", func() bool { return sender.count() >= 1 })

	started := time.Now()
	if err := sink.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Play did not return after Stop")
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("Stop took %s; the child's sleep is holding the pipe", took)
	}
	if sender.isSpeaking() {
		t.Error("still speaking after Stop")
	}
}

// A track change must not throw away what is already queued: that tail is the
// song that just ended, and it is what covers ffmpeg starting the next one.
// A seek is the opposite — the frames queued are from the position being left.
// A stream's first two packets are OpusHead and OpusTags: sending them as
// frames puts two junk packets into the room at the start of every song.
func TestTheStreamHeadersAreNotSentAsAudio(t *testing.T) {
	pages := writeFixturePages(t, [][][]byte{{[]byte("first-audio"), []byte("second-audio")}})
	script := writeScript(t, "cat "+pages[0])
	sink, sender := sinkFor(t, script)

	if err := sink.Play(context.Background(), client.SinkTrack{Path: "a.opus", PositionMs: 0}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	got := sender.recorded()
	if len(got) != 2 {
		t.Fatalf("frames sent = %d, want the two audio packets and no headers", len(got))
	}
	if string(got[0]) != "first-audio" || string(got[1]) != "second-audio" {
		t.Errorf("frames = %q, %q", got[0], got[1])
	}
}

func TestATrackChangeKeepsTheTailAndASeekDropsIt(t *testing.T) {
	streams := writeFixtureStreams(t,
		[][]byte{[]byte("a"), []byte("b")},
		[][]byte{[]byte("c"), []byte("d"), []byte("e")},
	)
	slow := writeScript(t, "cat "+streams[0], "sleep 30")
	fast := writeScript(t, "cat "+streams[1])

	sink, sender := sinkFor(t, slow)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- sink.Play(ctx1, client.SinkTrack{Path: "one.opus", PositionMs: 0}) }()
	waitFor(t, 5*time.Second, "the first track", func() bool { return sender.count() >= 1 })

	// The room moves on: the old run is cancelled, and what it queued stays.
	cancel1()
	<-done1
	if drained := sender.drains(); drained != 0 {
		t.Errorf("the track change drained the buffer (%d drains)", drained)
	}

	// A seek, on the other hand, must drop frames read from the old position.
	before := sender.drains()
	sink.bin = fast
	done2 := make(chan error, 1)
	go func() { done2 <- sink.Play(context.Background(), client.SinkTrack{Path: "two.opus", PositionMs: 0}) }()
	waitFor(t, 5*time.Second, "the second track", func() bool { return sender.count() >= 3 })
	if err := sink.Seek(context.Background(), 5_000); err != nil {
		t.Fatal(err)
	}
	if sender.drains() <= before {
		t.Error("a seek did not drop the frames read from the old position")
	}
	<-done2
}

func TestANewTrackWaitsForTheOldRunToLeave(t *testing.T) {
	streams := writeFixtureStreams(t,
		[][]byte{[]byte("a"), []byte("b")},
		[][]byte{[]byte("c"), []byte("d"), []byte("e")},
	)
	slow := writeScript(t, "cat "+streams[0], "sleep 30")
	fast := writeScript(t, "cat "+streams[1])

	sink, sender := sinkFor(t, slow)
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- sink.Play(ctx1, client.SinkTrack{Path: "one.opus", PositionMs: 0}) }()
	waitFor(t, 5*time.Second, "the first track", func() bool { return sender.count() >= 1 })

	cancel1()
	// The second Play must block until the first loop has actually left, then
	// run a clean stream of its own.
	done2 := make(chan error, 1)
	go func() {
		sink.bin = fast
		done2 <- sink.Play(context.Background(), client.SinkTrack{Path: "two.opus", PositionMs: 7_000})
	}()

	select {
	case err := <-done1:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("first Play = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first Play never returned after its context was cancelled")
	}
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("second Play: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second Play never ran")
	}
	// Two packets of the first run leaked to the sender before the cancel;
	// the second run's accounting must be its own.
	pos, _ := sink.PositionMs(context.Background())
	if want := int64(7_000 + 3*frameMs); pos != want {
		t.Errorf("second run position = %d, want %d (its own accounting)", pos, want)
	}
}

// A seek mid-play, with the real decoder and the real queue: the frames of the
// position being left cover the relaunch, the new position is what plays after
// it, and the position the sink reports is where the audible audio is — not the
// whole run ahead of it. This is the path the room's seek bar and the follower's
// drift correction both take.
func TestWithRealFFmpegASeekKeepsTheWireFed(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not on PATH")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "tone.ogg")
	gen := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=30",
		"-c:a", "libopus", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, out)
	}

	var logged bytes.Buffer
	conn := &fakeConn{}
	// Two seconds of buffer, the way the bot runs it.
	sender := NewConnSender(conn, 100, slog.New(slog.NewTextHandler(&logged, nil)), nil, nil)
	sink := NewSink("ffmpeg", sender, nil)

	// The wire: one frame every 20ms, exactly the pace the connection pulls at.
	var took atomic.Int64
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
				provider := conn.providerFor()
				if provider == nil {
					continue
				}
				if frame, err := provider.ProvideOpusFrame(); err == nil && len(frame) > 0 {
					took.Add(1)
				}
			}
		}
	}()

	done := make(chan error, 1)
	go func() { done <- sink.Play(context.Background(), client.SinkTrack{Path: src, PositionMs: 0}) }()

	// Let it settle into playing, then move the position the way a seek bar or
	// a drift correction does.
	time.Sleep(2 * time.Second)
	if got := took.Load(); got < 80 {
		t.Fatalf("the wire took %d frames in two seconds, want about 100", got)
	}
	if err := sink.Seek(context.Background(), 20_000); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)

	pos, _ := sink.PositionMs(context.Background())
	if pos < 20_000 || pos > 21_000 {
		t.Fatalf("position after a seek to 20s = %d, want 20s plus what has played since", pos)
	}
	if strings.Contains(logged.String(), "ran dry") {
		t.Errorf("the buffer ran dry across a seek:\n%s", logged.String())
	}

	sink.Stop(context.Background())
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Play did not return after Stop")
	}
}

func TestWithRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not on PATH")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "sine.ogg")
	gen := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:a", "libopus", src)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v: %s", err, out)
	}

	sink, sender := sinkFor(t, "ffmpeg")
	if err := sink.Play(context.Background(), client.SinkTrack{Path: src, PositionMs: 0}); err != nil {
		t.Fatalf("Play: %v", err)
	}
	// One second of audio in 20ms frames.
	if n := sender.count(); n < 45 || n > 55 {
		t.Errorf("packets for a one-second file = %d, want ~50", n)
	}
	pos, _ := sink.PositionMs(context.Background())
	if pos < 800 || pos > 1_200 {
		t.Errorf("position = %d, want about 1000", pos)
	}
}

// A song the room replaces near its end is faded out under the next one's
// first run; one replaced in the middle (a skip) is a cut; one stopped is
// over. The run's own command line says which it got.
func TestASongReplacedNearItsEndFadesUnderTheNext(t *testing.T) {
	streams := writeFixtureStreams(t,
		[][]byte{[]byte("a"), []byte("b")},
		[][]byte{[]byte("c")},
	)
	argsFile := filepath.Join(t.TempDir(), "args")
	slow := writeScript(t, "cat "+streams[0], "sleep 30")
	recording := writeScript(t, `printf '%s\n' "$*" > `+argsFile, "cat "+streams[1])

	cases := []struct {
		name       string
		durationMs int64 // the first song's; two packets (40ms) have been read
		stop       bool
		wantFade   bool
	}{
		{"near its end", 3_040, false, true},
		{"mid-song skip", 120_000, false, false},
		{"stopped", 6_040, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink, sender := sinkFor(t, slow)
			sink.SetLoudness(func(context.Context, string) (float64, bool) { return -15, true })
			ctx1, cancel1 := context.WithCancel(context.Background())
			done1 := make(chan error, 1)
			go func() {
				done1 <- sink.Play(ctx1, client.SinkTrack{Path: "one.opus", VariantID: "v1", DurationMs: tc.durationMs})
			}()
			waitFor(t, 5*time.Second, "the first song", func() bool { return sender.count() >= 2 })
			cancel1()
			<-done1
			if tc.stop {
				_ = sink.Stop(context.Background())
			}
			sink.bin = recording
			if err := sink.Play(context.Background(), client.SinkTrack{Path: "two.opus", VariantID: "v2"}); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			args := string(raw)
			if faded := strings.Contains(args, "afade=t=out"); faded != tc.wantFade {
				t.Fatalf("crossfaded = %v, want %v: %s", faded, tc.wantFade, args)
			}
			if tc.wantFade && !strings.Contains(args, "-ss 0.040 -t 3.000 -i one.opus") {
				t.Fatalf("the old song is not picked up where its run stopped reading: %s", args)
			}
			// Three seconds left: all three fade out, and the next rises over
			// six (twice that, at most six).
			if tc.wantFade && (!strings.Contains(args, "afade=t=out:st=0.000:d=3.000") || !strings.Contains(args, "afade=t=in:st=0:d=6.000")) {
				t.Fatalf("the fades are not three out and six in: %s", args)
			}
			// -15 LUFS is lifted to the bot's -9 target: twice the amplitude.
			if !strings.Contains(args, "volume=0.249") && !strings.Contains(args, "volume=0.250") {
				t.Fatalf("the song was not levelled: %s", args)
			}
		})
	}
}

// The crossfade's filter graph is one ffmpeg accepts, and its output is the
// new song's length: the old one only lies under its start.
func TestWithRealFFmpegACrossfadeIsTheNewSongsLength(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not on PATH")
	}
	dir := t.TempDir()
	tone := func(name string, hz, seconds int) string {
		path := filepath.Join(dir, name)
		gen := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "sine=frequency="+strconv.Itoa(hz)+":duration="+strconv.Itoa(seconds),
			"-c:a", "libopus", path)
		if out, err := gen.CombinedOutput(); err != nil {
			t.Fatalf("generate fixture: %v: %s", err, out)
		}
		return path
	}
	old, next := tone("old.ogg", 440, 4), tone("next.ogg", 660, 2)
	args := crossfadeArgs(old, 2_500, 1_500, 1_000, 1_500, 0.125, next, 0, 0, 0.125)
	cmd := exec.Command("ffmpeg", args...)
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if exit, ok := err.(*exec.ExitError); ok {
			stderr = string(exit.Stderr)
		}
		t.Fatalf("ffmpeg refused the crossfade: %v: %s", err, stderr)
	}
	reader := newOggReader(bytes.NewReader(out))
	packets := 0
	for {
		if _, err := reader.next(); err != nil {
			break
		}
		packets++
	}
	// Two headers, then two seconds of 20ms frames.
	if audio := packets - 2; audio < 90 || audio > 110 {
		t.Fatalf("the crossfade made %d frames, want ~100 (the new song's two seconds)", audio)
	}
}

func TestLevelGain(t *testing.T) {
	if got := LevelGain(-9, true); got != 1 {
		t.Errorf("a song at the target = %v, want 1", got)
	}
	if got := LevelGain(-3, true); got < 0.49 || got > 0.51 {
		t.Errorf("a master 6dB hot = %v, want ~0.5", got)
	}
	if got := LevelGain(-40, true); got != 4 {
		t.Errorf("a very quiet one = %v, want the 12dB ceiling", got)
	}
	if got := LevelGain(0, false); got != 1 {
		t.Errorf("an unknown level = %v, want 1", got)
	}
}

// A tail longer than the fade-out plays at full level first: only its last
// seconds fade.
func TestALongTailFadesOnlyItsEnd(t *testing.T) {
	args := strings.Join(crossfadeArgs("old.opus", 100_000, 5_000, 3_000, 6_000, 0.125, "new.opus", 0, 0, 0.125), " ")
	if !strings.Contains(args, "afade=t=out:st=2.000:d=3.000") {
		t.Fatalf("the fade-out does not start three seconds from the end of the tail: %s", args)
	}
}
