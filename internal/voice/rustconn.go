package voice

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	botgateway "github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

// RustConn is a guild's voice connection held by musoak-voice: disgo's
// voice.Conn on the outside, so the manager and the bot use it as they used
// disgo's own, while the voice gateway, UDP and DAVE (davey) run in Rust.
// Opus frames still come from the bot's provider, on the bot's steady clock.
//
// Like disgo's, it leaves the channel and removes itself from the manager
// when its connection ends; the sender's watchdog then rebuilds the join.
type RustConn struct {
	process *Process
	guildID snowflake.ID
	userID  snowflake.ID
	update  voice.StateUpdateFunc
	remove  func()
	logger  *slog.Logger

	mu        sync.Mutex
	channelID *snowflake.ID
	sessionID string
	token     string
	endpoint  string
	// sent is what the running connection was opened with; id names it.
	sent   string
	id     uint64
	opened chan struct{} // closed when the first connection is ready
	ready  bool          // opened is closed
	closed bool
	sender *steadySender

	// framesGo is false while the call's encryption cannot take frames; the
	// bot holds them then (see Holding).
	framesGo atomic.Bool
}

var _ voice.Conn = (*RustConn)(nil)

// NewRustConn is a voice.ConnCreateFunc for the manager, on process.
func NewRustConn(process *Process, logger *slog.Logger) voice.ConnCreateFunc {
	return func(guildID, userID snowflake.ID, update voice.StateUpdateFunc, remove func(), _ ...voice.ConnConfigOpt) voice.Conn {
		if logger == nil {
			logger = slog.Default()
		}
		return &RustConn{
			process: process,
			guildID: guildID,
			userID:  userID,
			update:  update,
			remove:  remove,
			logger:  logger,
			opened:  make(chan struct{}),
		}
	}
}

// Holding says whether frames should wait: the call's DAVE group is changing
// and cannot encrypt them yet.
func (c *RustConn) Holding() bool { return !c.framesGo.Load() }

func (c *RustConn) Gateway() voice.Gateway                       { return nil }
func (c *RustConn) UDP() voice.UDPConn                           { return nil }
func (c *RustConn) GuildID() snowflake.ID                        { return c.guildID }
func (c *RustConn) UserIDBySSRC(uint32) snowflake.ID             { return 0 }
func (c *RustConn) SetOpusFrameReceiver(voice.OpusFrameReceiver) {}
func (c *RustConn) SetEventHandlerFunc(voice.EventHandlerFunc)   {}

func (c *RustConn) ChannelID() *snowflake.ID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channelID
}

// Open joins channelID and returns once the voice connection is up.
func (c *RustConn) Open(ctx context.Context, channelID snowflake.ID, selfMute, selfDeaf bool) error {
	c.mu.Lock()
	c.channelID = &channelID
	opened := c.opened
	c.mu.Unlock()
	c.process.register(uint64(c.guildID), c)
	if err := c.update(ctx, c.guildID, &channelID, selfMute, selfDeaf); err != nil {
		return err
	}
	select {
	case <-opened:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close hangs up and leaves the channel.
func (c *RustConn) Close(ctx context.Context) {
	c.shut()
	_ = c.update(ctx, c.guildID, nil, false, false)
	c.remove()
}

// shut stops the audio and the connection, once.
func (c *RustConn) shut() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	sender := c.sender
	c.sender = nil
	c.mu.Unlock()
	if sender != nil {
		sender.Close()
	}
	_ = c.process.send(msgDisconnect, uint64(c.guildID), nil)
	c.process.unregister(uint64(c.guildID), c)
}

func (c *RustConn) HandleVoiceStateUpdate(update botgateway.EventVoiceStateUpdate) {
	if update.GuildID != c.guildID || update.UserID != c.userID {
		return
	}
	if update.ChannelID == nil {
		// Out of the channel (moved out, kicked, or our own leave).
		c.shut()
		return
	}
	c.mu.Lock()
	c.channelID = update.ChannelID
	c.sessionID = update.SessionID
	c.mu.Unlock()
	c.connect()
}

func (c *RustConn) HandleVoiceServerUpdate(update botgateway.EventVoiceServerUpdate) {
	if update.GuildID != c.guildID || update.Endpoint == nil {
		return
	}
	c.mu.Lock()
	c.token = update.Token
	c.endpoint = *update.Endpoint
	c.mu.Unlock()
	c.connect()
}

// connect opens the voice connection once the session and the server are
// both known, and again when either changes (Discord moved the call to
// another voice server).
func (c *RustConn) connect() {
	c.mu.Lock()
	if c.closed || c.channelID == nil || c.sessionID == "" || c.token == "" || c.endpoint == "" {
		c.mu.Unlock()
		return
	}
	params := c.sessionID + "\x00" + c.token + "\x00" + c.endpoint
	if params == c.sent {
		c.mu.Unlock()
		return
	}
	c.sent = params
	c.id = c.process.nextID.Add(1)
	c.framesGo.Store(false)
	payload, _ := json.Marshal(map[string]any{
		"id":         c.id,
		"channel_id": c.channelID.String(),
		"user_id":    c.userID.String(),
		"session_id": c.sessionID,
		"token":      c.token,
		"endpoint":   c.endpoint,
	})
	c.mu.Unlock()
	if err := c.process.send(msgConnect, uint64(c.guildID), payload); err != nil {
		c.logger.Error("voice: could not start the voice connection", "guild", c.guildID, "error", err)
	}
}

// event is one report from musoak-voice about this guild.
func (c *RustConn) event(event voiceEvent) {
	c.mu.Lock()
	if event.ID != c.id || c.closed {
		c.mu.Unlock()
		return
	}
	switch event.Event {
	case "ready":
		c.framesGo.Store(event.DaveVersion == 0)
		if !c.ready {
			c.ready = true
			close(c.opened)
		}
		c.mu.Unlock()
	case "dave":
		c.framesGo.Store(event.Ready)
		c.mu.Unlock()
		if !event.Ready {
			c.logger.Info("voice: holding frames while the DAVE group changes", "guild", c.guildID)
		}
	case "closed":
		c.mu.Unlock()
		reason := event.Reason
		if event.Code != nil {
			reason = fmt.Sprintf("%s (code %d)", reason, *event.Code)
		}
		c.logger.Warn("voice: the voice connection ended", "guild", c.guildID, "reason", reason)
		c.end()
	default:
		c.mu.Unlock()
	}
}

// processGone is the voice process dying under this connection.
func (c *RustConn) processGone() {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if !closed {
		c.end()
	}
}

// end is the connection lost from the far side: like disgo's, it leaves the
// channel and drops out of the manager, and the sender's watchdog sees the
// audio stop and rebuilds the join.
func (c *RustConn) end() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.Close(ctx)
	}()
}

// SetOpusFrameProvider starts sending provider's frames on the steady clock,
// replacing whatever was sending.
func (c *RustConn) SetOpusFrameProvider(provider voice.OpusFrameProvider) {
	c.mu.Lock()
	old := c.sender
	c.sender = nil
	if provider != nil && !c.closed {
		c.sender = newSteadySender(c.logger, provider, c.writeFrame, c.SetSpeaking)
		c.sender.Open()
	}
	c.mu.Unlock()
	if old != nil {
		old.Close()
	}
}

// writeFrame hands one frame to the voice process, to go out now.
func (c *RustConn) writeFrame(frame []byte) error {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return net.ErrClosed
	}
	if err := c.process.send(msgAudio, uint64(c.guildID), frame); err != nil {
		// The process is gone: the connection with it, and the sender ends.
		return fmt.Errorf("%w: %v", net.ErrClosed, err)
	}
	return nil
}

func (c *RustConn) SetSpeaking(_ context.Context, flags voice.SpeakingFlags) error {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return net.ErrClosed
	}
	return c.process.send(msgSpeaking, uint64(c.guildID), []byte{byte(flags)})
}
