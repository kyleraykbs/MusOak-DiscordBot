package voice

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/disgoorg/disgo/voice"
)

// NewSteadySender is the connection's audio sender: it pulls a frame from the
// provider and writes it to the voice socket every 20ms, on a schedule that
// does not drift. It replaces disgo's own (voice.WithConnAudioSenderCreateFunc).
//
// disgo's sender sleeps whole milliseconds against a wall-clock millisecond
// count, and forgives any lateness past 40ms by restarting its clock from now.
// Every hiccup - a slow pull, a GC pause, the speaking flag's websocket write,
// which it makes inside the loop - was time lost for good: the frames went out
// late and stayed late, the bot's position fell behind the room's, and the
// room's drift correction caught it up with a seek, heard as a skip.
//
// This one keeps an absolute schedule on the monotonic clock: frame n is due at
// start + n*20ms. A frame that is late goes at once and the ones behind it
// catch up, as long as the lag is under maxCatchUp; a stall longer than that is
// not chased - the schedule starts over from now, because a burst of that much
// audio overruns the listeners' jitter buffers and is heard as a jump anyway.
// The speaking flag goes out on its own goroutine: the first frame of a run
// waits for it (briefly - Discord wants it first), nothing else does.
func NewSteadySender(logger *slog.Logger, provider voice.OpusFrameProvider, conn voice.Conn) voice.AudioSender {
	return newSteadySender(logger, provider,
		func(frame []byte) error {
			_, err := conn.UDP().Write(frame)
			return err
		},
		conn.SetSpeaking)
}

// maxCatchUp is the most lateness the sender makes up by sending frames back to
// back: ten frames, which a listener's jitter buffer takes in its stride.
const maxCatchUp = 200 * time.Millisecond

// silentFramesAfterAudio is how many silence frames follow the last real one
// before the speaking flag is dropped, as Discord asks (and disgo does).
const silentFramesAfterAudio = 5

// stallWorthSaying is how late a frame has to be before the log hears of it.
const stallWorthSaying = 100 * time.Millisecond

type steadySender struct {
	logger      *slog.Logger
	provider    voice.OpusFrameProvider
	write       func([]byte) error
	setSpeaking func(context.Context, voice.SpeakingFlags) error
	interval    time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once

	// speak carries the latest speaking flag to the goroutine that sends it.
	// One slot: a flag that is superseded before it went out need not go.
	speak chan speakingFlag

	// Only the send loop touches these.
	speaking     bool
	silentFrames int
}

func newSteadySender(logger *slog.Logger, provider voice.OpusFrameProvider, write func([]byte) error, setSpeaking func(context.Context, voice.SpeakingFlags) error) *steadySender {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &steadySender{
		logger:      logger,
		provider:    provider,
		write:       write,
		setSpeaking: setSpeaking,
		interval:    frameMs * time.Millisecond,
		ctx:         ctx,
		cancel:      cancel,
		speak:       make(chan speakingFlag, 1),
	}
}

// speakingFlag is one flag on its way to the gateway; sent is closed once it
// went (or was given up on).
type speakingFlag struct {
	flag voice.SpeakingFlags
	sent chan struct{}
}

// speakingFirstWait is how long the first frame of a run of audio waits for
// its speaking flag: Discord wants the flag before the audio, and a gateway
// slower than this is not worth more silence.
const speakingFirstWait = time.Second

// Open starts sending. The connection calls it once, right after building the
// sender.
func (s *steadySender) Open() {
	go s.announce()
	go s.run()
}

// Close stops sending; a pull already under way finishes first.
func (s *steadySender) Close() {
	s.once.Do(s.cancel)
}

func (s *steadySender) run() {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()

	next := time.Now()
	for {
		if s.ctx.Err() != nil {
			return
		}
		if !s.send() {
			s.Close()
			return
		}
		next = next.Add(s.interval)
		wait := time.Until(next)
		if wait > 0 {
			timer.Reset(wait)
			select {
			case <-s.ctx.Done():
				return
			case <-timer.C:
			}
			continue
		}
		// Late: the next frame goes now, and the schedule stays where it was so
		// the frames behind it catch up - unless it is too far behind for that.
		if late := -wait; late > maxCatchUp {
			if late >= stallWorthSaying {
				s.logger.Warn("voice: the audio sender fell behind; carrying on from here",
					"late_ms", late.Milliseconds())
			}
			next = time.Now()
		}
	}
}

// send is one frame's turn: the next frame, or silence while there is none.
// It reports false when the connection is gone for good.
func (s *steadySender) send() bool {
	frame, err := s.provider.ProvideOpusFrame()
	if err != nil && !errors.Is(err, io.EOF) {
		s.logger.Error("voice: reading an audio frame", "error", err)
		return true
	}
	if len(frame) == 0 {
		if s.silentFrames > 0 {
			s.silentFrames--
			return s.sent(s.write(voice.SilenceAudioFrame))
		}
		if s.speaking {
			s.speaking = false
			s.announceFlag(voice.SpeakingFlagNone)
		}
		return true
	}
	if !s.speaking {
		s.speaking = true
		s.silentFrames = silentFramesAfterAudio
		// Discord wants the speaking flag before the audio it announces, so
		// the first frame of a run waits for it - briefly; the frames behind
		// it catch up.
		sent := s.announceFlag(voice.SpeakingFlagMicrophone)
		select {
		case <-sent:
		case <-time.After(speakingFirstWait):
		case <-s.ctx.Done():
			return true
		}
	}
	return s.sent(s.write(frame))
}

// sent sorts a write's error: a closed socket or gateway ends the sender, as
// disgo's does, and the ConnSender's watchdog takes it from there.
func (s *steadySender) sent(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, voice.ErrGatewayNotConnected) {
		return false
	}
	s.logger.Error("voice: sending audio", "error", err)
	return true
}

// announceFlag hands the speaking flag to its goroutine, replacing one that has
// not gone out yet, and returns what closes once it has.
func (s *steadySender) announceFlag(flag voice.SpeakingFlags) <-chan struct{} {
	next := speakingFlag{flag: flag, sent: make(chan struct{})}
	for {
		select {
		case s.speak <- next:
			return next.sent
		default:
		}
		select {
		case superseded := <-s.speak:
			close(superseded.sent)
		default:
		}
	}
}

// announce sends the speaking flags, off the audio's clock.
func (s *steadySender) announce() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case next := <-s.speak:
			ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
			err := s.setSpeaking(ctx, next.flag)
			cancel()
			close(next.sent)
			if err != nil && s.ctx.Err() == nil && !errors.Is(err, voice.ErrGatewayNotConnected) {
				s.logger.Warn("voice: setting the speaking flag", "error", err)
			}
		}
	}
}

var _ voice.AudioSender = (*steadySender)(nil)
