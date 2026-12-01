package bot

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
	davesession "github.com/thomas-vilte/dave-go/session"

	botvoice "github.com/kyleraykbs/MusOak-DiscordBot/internal/voice"
)

// voiceHub owns the voice side: one connection per guild, fed by the gateway
// events discordgo already delivers.
//
// discordgo keeps the gateway, the commands and the modals — everything that
// works. The audio leg is disgo's voice package with dave-go, because Discord
// has required the DAVE (E2EE) handshake on non-stage voice since March 2026
// and discordgo has never implemented it: its voice socket is closed with
// 4017 before a single frame is sent.
type voiceHub struct {
	session *discordgo.Session
	logger  *slog.Logger

	mu      sync.Mutex
	manager voice.Manager
	// daves are dave-go's own sessions, one per guild's connection, captured
	// when the connection makes it: each knows whether its group is
	// mid-change, which is when that channel's frames have to wait rather than
	// go out under an epoch nobody is listening on yet. One shared session was
	// whichever connection made one last, so a second server's join decided
	// when the first server's audio held.
	daves map[string]*davesession.Session
}

func newVoiceHub(session *discordgo.Session, logger *slog.Logger) *voiceHub {
	return &voiceHub{session: session, logger: logger, daves: map[string]*davesession.Session{}}
}

// start builds the manager once the bot's own user id is known — for a bot
// that is its application id. dave-go is the DAVE session: pure Go, no cgo,
// so the binary stays static.
func (h *voiceHub) start(userID string) error {
	id, err := snowflake.Parse(userID)
	if err != nil {
		return fmt.Errorf("voice: bot user id %q: %w", userID, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.manager = voice.NewManager(h.stateUpdate, id,
		voice.WithLogger(h.logger),
		// Each connection gets a DAVE session hook that knows its guild. A
		// connection's own options are applied after the manager's, so this
		// one is what the connection uses.
		voice.WithConnCreateFunc(func(guildID, userID snowflake.ID, update voice.StateUpdateFunc, remove func(), opts ...voice.ConnConfigOpt) voice.Conn {
			guild := guildID.String()
			opts = append(opts, voice.WithConnDaveSessionCreateFunc(davesession.CreateFunc(
				// A commit Discord never confirms used to cost 15 seconds of
				// silence before the session's recovery started; it normally
				// confirms in well under a second.
				davesession.WithRecoveryTimeout(daveRecoveryTimeout),
				davesession.WithSessionHook(func(session *davesession.Session) {
					h.mu.Lock()
					h.daves[guild] = session
					h.mu.Unlock()
					h.logger.Debug("voice: dave session ready", "guild", guild)
				}),
			)),
				// Frames go out on a clock that does not drift: disgo's own
				// sender let every hiccup put the bot further behind the room.
				voice.WithConnAudioSenderCreateFunc(botvoice.NewSteadySender))
			return voice.NewConn(guildID, userID, update, remove, opts...)
		}),
	)
	return nil
}

// holdFrames is what a guild's sink asks before handing a frame over: true
// while that channel's DAVE group is changing, so the frame waits in the
// buffer instead of being sent under an epoch the listeners have left.
func (h *voiceHub) holdFrames(guildID string) func() bool {
	return func() bool {
		h.mu.Lock()
		session := h.daves[guildID]
		h.mu.Unlock()
		if session == nil {
			return false
		}
		return session.ShouldHoldFrames()
	}
}

// daveRecoveryTimeout is how long a DAVE commit or recovery waits on Discord
// before the session tries again.
const daveRecoveryTimeout = 5 * time.Second

// daveBrokenAfter is how long a channel's DAVE session may be without a working
// epoch before the connection is rebuilt: time for its own recovery to try
// twice. The frames it sends meanwhile are encrypted under keys the listeners
// do not have - the bot is in the call, sending, and silent.
const daveBrokenAfter = 12 * time.Second

// daveBroken is what a guild's sender asks to find a call whose audio nobody
// can hear: a DAVE session that lost its epoch and did not get it back. Its
// own recovery gives up after a few tries and says "a full voice reconnect is
// required"; this is that reconnect's trigger.
func (h *voiceHub) daveBroken(guildID string) func() bool {
	return func() bool {
		h.mu.Lock()
		session := h.daves[guildID]
		h.mu.Unlock()
		if session == nil {
			return false
		}
		state := session.State()
		return state.ProtocolVersion != 0 && !state.DegradedSince.IsZero() &&
			time.Since(state.DegradedSince) > daveBrokenAfter
	}
}

// forgetDave drops a guild's DAVE session with its connection, so nothing
// asks a session that belongs to a hung-up call.
func (h *voiceHub) forgetDave(guildID string) {
	h.mu.Lock()
	delete(h.daves, guildID)
	h.mu.Unlock()
}

// stateUpdate is what a voice connection asks for: send this voice state to
// the gateway. discordgo's manual join is exactly that — op 4 and nothing
// else — and a nil channel is the disconnect.
func (h *voiceHub) stateUpdate(ctx context.Context, guildID snowflake.ID, channelID *snowflake.ID, selfMute, selfDeaf bool) error {
	channel := ""
	if channelID != nil {
		channel = channelID.String()
	}
	return h.session.ChannelVoiceJoinManual(guildID.String(), channel, selfMute, selfDeaf)
}

// handleState forwards a voice state update — ours alone; other people's are
// the connection's business to ignore, and it does.
func (h *voiceHub) handleState(update *discordgo.VoiceStateUpdate) {
	h.mu.Lock()
	manager := h.manager
	h.mu.Unlock()
	if manager == nil || h.session.State.User == nil || update.UserID != h.session.State.User.ID {
		return
	}
	manager.HandleVoiceStateUpdate(voiceStateEvent(update))
}

// handleServer forwards a voice server update.
func (h *voiceHub) handleServer(update *discordgo.VoiceServerUpdate) {
	h.mu.Lock()
	manager := h.manager
	h.mu.Unlock()
	if manager == nil {
		return
	}
	manager.HandleVoiceServerUpdate(voiceServerEvent(update))
}

// open puts the guild's connection on a channel, creating the connection on
// first use. It returns once the voice gateway is up, which is what the sink
// needs before it streams anything.
func (h *voiceHub) open(ctx context.Context, guildID, channelID string) (voice.Conn, error) {
	h.mu.Lock()
	manager := h.manager
	h.mu.Unlock()
	if manager == nil {
		return nil, fmt.Errorf("voice: not connected to Discord yet")
	}
	guild, err := snowflake.Parse(guildID)
	if err != nil {
		return nil, fmt.Errorf("voice: guild %q: %w", guildID, err)
	}
	channel, err := snowflake.Parse(channelID)
	if err != nil {
		return nil, fmt.Errorf("voice: channel %q: %w", channelID, err)
	}
	conn := manager.CreateConn(guild)
	if current := conn.ChannelID(); current != nil && *current == channel {
		return conn, nil // already there
	}
	if err := conn.Open(ctx, channel, false, false); err != nil {
		// A join that failed or timed out leaves a connection that never
		// finished its handshake but already names the channel; kept, the next
		// open would take it for "already there". It is hung up and dropped,
		// so the next try starts clean.
		conn.Close(context.WithoutCancel(ctx))
		manager.RemoveConn(guild)
		return nil, fmt.Errorf("joining the voice channel: %w", err)
	}
	return conn, nil
}

// reconnect replaces the guild's voice connection: the old one is hung up and
// dropped from the manager, so the next open builds a fresh voice gateway, UDP
// socket and DAVE session, and re-joins the channel.
//
// It is what the sink's sender asks for when a connection has stopped taking
// audio. Re-installing a frame provider cannot fix that: disgo's voice conn
// closes and unregisters itself when its voice gateway drops — which takes the
// bot out of the channel — and what the frames were being handed to is then a
// closed socket.
func (h *voiceHub) reconnect(ctx context.Context, guildID, channelID string) (voice.Conn, error) {
	h.drop(ctx, guildID)
	return h.open(ctx, guildID, channelID)
}

// drop hangs up the guild's connection and removes it from the manager, so the
// next open builds a new one from scratch.
func (h *voiceHub) drop(ctx context.Context, guildID string) {
	h.mu.Lock()
	manager := h.manager
	h.mu.Unlock()
	if manager == nil {
		return
	}
	guild, err := snowflake.Parse(guildID)
	if err != nil {
		return
	}
	if conn := manager.GetConn(guild); conn != nil {
		conn.Close(ctx)
		manager.RemoveConn(guild)
	}
	h.forgetDave(guildID)
}

// closeAll hangs up every voice connection: the process is going away, and a
// bot that is still "in" the channel waits for Discord to time it out instead
// of leaving. It also stops each connection's own voice gateway and UDP
// socket, which nothing else ends.
func (h *voiceHub) closeAll(ctx context.Context) {
	h.mu.Lock()
	manager := h.manager
	h.mu.Unlock()
	if manager == nil {
		return
	}
	manager.Close(ctx)
}

// close leaves the guild's voice channel, if it is in one.
func (h *voiceHub) close(ctx context.Context, guildID string) {
	h.mu.Lock()
	manager := h.manager
	h.mu.Unlock()
	if manager == nil {
		return
	}
	guild, err := snowflake.Parse(guildID)
	if err != nil {
		return
	}
	if conn := manager.GetConn(guild); conn != nil {
		conn.Close(ctx)
	}
	h.forgetDave(guildID)
}

// voiceStateEvent maps discordgo's event onto disgo's.
func voiceStateEvent(update *discordgo.VoiceStateUpdate) gateway.EventVoiceStateUpdate {
	event := gateway.EventVoiceStateUpdate{
		VoiceState: discord.VoiceState{
			GuildID:   snowflakeID(update.GuildID),
			UserID:    snowflakeID(update.UserID),
			SessionID: update.SessionID,
			SelfMute:  update.SelfMute,
			SelfDeaf:  update.SelfDeaf,
		},
	}
	if update.ChannelID != "" {
		channel := snowflakeID(update.ChannelID)
		event.ChannelID = &channel
	}
	return event
}

// voiceServerEvent maps discordgo's event onto disgo's.
func voiceServerEvent(update *discordgo.VoiceServerUpdate) gateway.EventVoiceServerUpdate {
	event := gateway.EventVoiceServerUpdate{
		GuildID: snowflakeID(update.GuildID),
		Token:   update.Token,
	}
	if update.Endpoint != "" {
		endpoint := update.Endpoint
		event.Endpoint = &endpoint
	}
	return event
}

// snowflakeID reads an id Discord sent; anything unreadable is zero, which
// every consumer treats as "not this one".
func snowflakeID(raw string) snowflake.ID {
	id, err := snowflake.Parse(raw)
	if err != nil {
		return 0
	}
	return id
}
