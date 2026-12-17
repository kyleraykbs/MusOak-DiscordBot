package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	disgovoice "github.com/disgoorg/disgo/voice"

	"github.com/kyleraykbs/MusOak/pkg/client"

	"github.com/kyleraykbs/MusOak-DiscordBot/internal/state"
	"github.com/kyleraykbs/MusOak-DiscordBot/internal/voice"
)

// guildState is one Discord server's runtime: where the bot's voice
// connection is and which participant is streaming into it.
type guildState struct {
	mu sync.Mutex
	// voiceChannel is the channel the bot's connection sits in, "" when out.
	voiceChannel string
	run          *participantRun
	// emptyTimer counts down the grace before leaving a channel nobody is
	// left in.
	emptyTimer *time.Timer
	// audioRestarts counts the joins rebuilt because the audio gave up, within
	// audioRestartWindow of each other.
	audioRestarts    int
	lastAudioRestart time.Time
}

// participantRun is one live participant: the room it follows and how to end it.
type participantRun struct {
	roomID string
	cancel context.CancelFunc
	done   chan struct{}
	// stopAudio ends this run's voice sender, once its loop has left. Nil when
	// the run has no audio leg of its own (tests build one to be stopped).
	stopAudio func()
}

func (r *participantRun) stop() {
	r.cancel()
	<-r.done // nothing else waits on the channel while a lock is held
	if r.stopAudio != nil {
		// After the loop, never before: the loop is what sends, and a sender
		// closed under it turns its last frame into a failed playback.
		r.stopAudio()
	}
}

// guild fetches (creating on first use) a guild's runtime.
func (b *Bot) guild(guildID string) *guildState {
	b.mu.Lock()
	defer b.mu.Unlock()
	g, ok := b.guilds[guildID]
	if !ok {
		g = &guildState{}
		b.guilds[guildID] = g
	}
	return g
}

// startGuild puts the bot's voice connection on channelID and its participant
// on that channel's room, creating the room when the channel has none yet. It
// is idempotent: a bot already playing there is left alone.
func (b *Bot) startGuild(ctx context.Context, guildID, channelID string) (string, error) {
	// Every network leg of the join is bounded: the room lookup and creation,
	// Discord's voice handshake, and the room membership behind it all wait on
	// somebody else answering. An answer that never came used to leave the
	// command thinking forever and the bot convinced it was joining - with
	// nothing to retry, because the half-built connection stayed in the
	// manager.
	ctx, cancel := context.WithTimeout(ctx, voiceJoinTimeout)
	defer cancel()

	roomID, err := b.ensureRoom(ctx, guildID, channelID)
	if err != nil {
		return "", err
	}

	g := b.guild(guildID)
	g.mu.Lock()
	already := g.voiceChannel == channelID && g.run != nil && g.run.roomID == roomID
	g.mu.Unlock()
	if already {
		return roomID, nil
	}

	// Move the connection first: a participant must never stream into a voice
	// connection that has changed channels under it.
	g.mu.Lock()
	previous := g.voiceChannel
	g.mu.Unlock()
	b.stopParticipant(g)
	// A move is the bot leaving the channel it was in, and that channel's room
	// ends with it, as it does on /leave.
	if previous != "" && previous != channelID {
		b.endRoom(ctx, guildID, previous)
	}
	conn, err := b.voice.open(ctx, guildID, channelID)
	if err != nil {
		return "", err
	}
	if err := b.startParticipant(ctx, g, guildID, channelID, roomID, conn); err != nil {
		return "", err
	}
	// Where a restart comes back to.
	if err := b.store.SetPresent(ctx, guildID, channelID); err != nil {
		b.logger.Warn("bot: could not remember the voice channel", "error", err)
	}
	return roomID, nil
}

// voiceJoinTimeout bounds one join: the voice handshake with Discord and the
// room membership that follows it. A var so a test can shorten it.
var voiceJoinTimeout = 20 * time.Second

// stopParticipant ends the guild's participant and waits for it to leave. It
// releases the guild lock before waiting, because the participant's own exit
// path takes that lock.
func (b *Bot) stopParticipant(g *guildState) {
	g.mu.Lock()
	run := g.run
	g.run = nil
	g.mu.Unlock()
	if run != nil {
		run.stop()
	}
}

// ensureRoom resolves the voice channel's room, creating and remembering one
// when the channel has never been used.
func (b *Bot) ensureRoom(ctx context.Context, guildID, channelID string) (string, error) {
	roomID, ok, err := b.store.RoomFor(ctx, guildID, channelID)
	if err != nil {
		return "", fmt.Errorf("reading the room mapping: %w", err)
	}
	if ok {
		return roomID, nil
	}

	name := b.roomName(guildID, channelID)

	// A room with this channel's name may already be there: the bot was
	// restarted with a fresh state, or the room was left behind. Rejoining it
	// is what keeps one voice channel from having two rooms with its name.
	if existing, ok := b.existingRoomFor(ctx, name); ok {
		if err := b.store.SetRoom(ctx, guildID, channelID, existing); err != nil {
			return "", fmt.Errorf("remembering the room: %w", err)
		}
		b.logger.Info("bot: joining the room this channel already has",
			"guild", guildID, "channel", channelID, "room", existing, "name", name)
		return existing, nil
	}

	// The bot is the speaker: everybody in the voice channel hears it there, so
	// somebody opening the room on the web starts "in the room with the
	// speaker", muted, instead of hearing the song twice. They can still say
	// they are somewhere else and play it on their own device.
	var created *client.RoomClient
	err = b.accounts.withPlaceholder(ctx, func(c *client.Client) error {
		var err error
		created, err = c.CreateRoomWith(ctx, client.RoomOptions{
			Name: name, Controls: "everyone", Mode: client.ModeSpeaker,
		})
		if err == nil {
			holdPlace(ctx, created)
		}
		return err
	})
	if err != nil {
		return "", fmt.Errorf("creating the room: %w", err)
	}
	if err := b.store.SetRoom(ctx, guildID, channelID, created.RoomID); err != nil {
		return "", fmt.Errorf("remembering the room: %w", err)
	}
	b.logger.Info("bot: opened a room for a voice channel",
		"guild", guildID, "channel", channelID, "room", created.RoomID, "name", name)
	return created.RoomID, nil
}

// roomName is what the room for a voice channel is called: "Server · Channel".
// The server's name keeps two Discord servers that both have a "General" from
// sharing one room - a room the bot did not remember is found again by its
// name. Without a gateway state to ask (in tests) the ids stand in.
func (b *Bot) roomName(guildID, channelID string) string {
	channel, server := channelID, guildID
	if b.session != nil && b.session.State != nil {
		if found, err := b.session.State.Channel(channelID); err == nil && found.Name != "" {
			channel = found.Name
		}
		if found, err := b.session.State.Guild(guildID); err == nil && found.Name != "" {
			server = found.Name
		}
	}
	if server == "" {
		return channel
	}
	return server + " · " + channel
}

// existingRoomFor finds a room this channel should use instead of a new one:
// one already named after it.
func (b *Bot) existingRoomFor(ctx context.Context, name string) (string, bool) {
	if name == "" {
		return "", false
	}
	var rooms []client.Room
	err := b.accounts.withPlaceholder(ctx, func(c *client.Client) error {
		var err error
		rooms, err = c.Rooms(ctx)
		return err
	})
	if err != nil {
		b.logger.Warn("bot: could not list the rooms", "error", err)
		return "", false
	}
	return pickRoomByName(rooms, name, b.accounts.placeholderID())
}

// pickRoomByName chooses the room a voice channel belongs to when nothing is
// remembered for it. The bot being in a room with that name is the strongest
// signal — it is the room the bot made — then a room somebody is actually
// listening in, then the newest of them.
func pickRoomByName(rooms []client.Room, name, placeholder string) (string, bool) {
	best := ""
	var bestIn, bestLive bool
	var bestAt int64
	for _, room := range rooms {
		if room.Name != name {
			continue
		}
		in := placeholder != "" && room.HasMember(placeholder)
		live := len(room.Members) > 0
		if best == "" || betterRoom(in, live, room.CreatedAtMs, bestIn, bestLive, bestAt) {
			best, bestIn, bestLive, bestAt = room.ID, in, live, room.CreatedAtMs
		}
	}
	return best, best != ""
}

// betterRoom ranks two candidates for the room a channel should use.
func betterRoom(in, live bool, at int64, bestIn, bestLive bool, bestAt int64) bool {
	if in != bestIn {
		return in
	}
	if live != bestLive {
		return live
	}
	return at > bestAt
}

// joinRoomAsPlaceholder joins the room as the placeholder. A room the server
// no longer has — it closed while nobody was in it — is not an error to hand
// the user: the mapping is forgotten, a fresh room is opened for the channel
// and this member joins that instead.
func (b *Bot) joinRoomAsPlaceholder(ctx context.Context, guildID, channelID, roomID string) (*client.RoomClient, error) {
	var room *client.RoomClient
	err := b.accounts.withPlaceholder(ctx, func(c *client.Client) error {
		var err error
		room, err = c.JoinRoom(ctx, roomID)
		if err == nil {
			holdPlace(ctx, room)
		}
		return err
	})
	if err == nil {
		// The room is still there, and so is the placeholder's queue in it:
		// songs keep their turns while the bot is away, and the server never
		// takes a member out for a lost connection. What is gone has played.
		b.pruneDiscordQueue(ctx, room)
		return room, nil
	}
	if !client.IsNotFound(err) {
		return nil, fmt.Errorf("joining room %s: %w", roomID, err)
	}

	b.logger.Info("bot: the mapped room is gone; opening a new one", "room", roomID)
	// The songs somebody queued through Discord come along: their attribution
	// moves to the new room, and the restore below puts them back there.
	carried, carryErr := b.store.QueuedForRoom(ctx, roomID)
	if carryErr != nil {
		b.logger.Warn("bot: reading the queue of a gone room", "error", carryErr)
	}
	if forgetErr := b.store.ForgetRoom(ctx, guildID, channelID); forgetErr != nil {
		b.logger.Warn("bot: forgetting a gone room", "error", forgetErr)
	}
	fresh, createErr := b.ensureRoom(ctx, guildID, channelID)
	if createErr != nil {
		return nil, createErr
	}
	err = b.accounts.withPlaceholder(ctx, func(c *client.Client) error {
		var err error
		room, err = c.JoinRoom(ctx, fresh)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("joining the new room %s: %w", fresh, err)
	}
	for _, row := range carried {
		if err := b.store.RememberQueued(ctx, state.Queued{
			RoomID: fresh, ItemID: row.ItemID, DiscordID: row.DiscordID, TrackID: row.TrackID,
		}); err != nil {
			b.logger.Warn("bot: carrying a queued song to the new room", "error", err)
		}
	}
	b.restoreDiscordQueue(ctx, room)
	return room, nil
}

// itemIDs is the room items a set of remembered rows stands for.
func itemIDs(rows []state.Queued) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ItemID)
	}
	return ids
}

// restoreDiscordQueue puts back the songs somebody queued through Discord when
// the room no longer holds them.
//
// A member who leaves takes their queue with them, and the server removes a
// member whose event socket was away past its grace - so a blink costs the
// placeholder everything queued from Discord, which is a queue nobody can
// retype. The bot remembers what it queued and for whom, so rejoining puts it
// back in the same order, under the same Discord user.
func (b *Bot) restoreDiscordQueue(ctx context.Context, room *client.RoomClient) {
	rows, err := b.store.QueuedForRoom(ctx, room.RoomID)
	if err != nil || len(rows) == 0 {
		return
	}
	snapshot, err := room.Snapshot(ctx)
	if err != nil {
		return
	}
	present := map[string]bool{}
	for _, item := range snapshot.Queues[room.MemberID] {
		present[item.TrackID] = true
	}
	missing, forget := planRestore(rows, present)
	if len(missing) == 0 {
		if len(forget) > 0 {
			_ = b.store.ForgetQueued(ctx, room.RoomID, forget...)
		}
		return
	}

	trackIDs := make([]string, 0, len(missing))
	for _, row := range missing {
		trackIDs = append(trackIDs, row.TrackID)
	}
	after, err := room.QueueMany(ctx, trackIDs)
	if err != nil {
		if client.IsNotFound(err) {
			// The room went away between the join and the queue, so there is
			// nothing to put back into it: the caller opens a fresh room for
			// the channel, and the rows were the gone room's.
			b.logger.Info("bot: the room is gone; nothing to put back", "room", room.RoomID)
			if err := b.store.ForgetQueued(ctx, room.RoomID, itemIDs(rows)...); err != nil {
				b.logger.Warn("bot: forgetting a gone room's queue", "error", err)
			}
			return
		}
		b.logger.Warn("bot: could not put the Discord queue back", "room", room.RoomID, "error", err)
		return
	}
	// The old items are gone with the membership; the new ones are these.
	if err := b.store.ForgetQueued(ctx, room.RoomID, forget...); err != nil {
		b.logger.Warn("bot: forgetting restored items", "error", err)
	}
	queued := after.Queues[room.MemberID]
	byTrack := map[string][]client.QueueItem{}
	for _, item := range queued {
		byTrack[item.TrackID] = append(byTrack[item.TrackID], item)
	}
	restored := 0
	for _, row := range missing {
		items := byTrack[row.TrackID]
		if len(items) == 0 {
			continue
		}
		item := items[0]
		byTrack[row.TrackID] = items[1:]
		if err := b.store.RememberQueued(ctx, state.Queued{
			RoomID: room.RoomID, ItemID: item.ID, DiscordID: row.DiscordID, TrackID: item.TrackID,
		}); err != nil {
			b.logger.Warn("bot: re-attributing a restored song", "error", err)
		}
		restored++
	}
	b.logger.Info("bot: put the Discord queue back after a drop",
		"room", room.RoomID, "songs", restored)
}

// planRestore decides what a re-join has to put back: the attributed songs the
// room no longer holds (they went with the membership) and the attribution
// rows whose items are gone. Pure, so the decision is testable on its own.
func planRestore(rows []state.Queued, present map[string]bool) (missing []state.Queued, forget []string) {
	for _, row := range rows {
		if present[row.TrackID] {
			continue // still queued: the room kept it
		}
		missing = append(missing, row)
		forget = append(forget, row.ItemID)
	}
	return missing, forget
}

// startParticipant attaches a fresh participant — the placeholder's
// membership, a voice sink, and the play tracker — and runs it until the room
// closes or it is replaced. ctx bounds the join (see startGuild); the audio
// itself lives on the service lifetime.
func (b *Bot) startParticipant(ctx context.Context, g *guildState, guildID, channelID, roomID string, conn disgovoice.Conn) error {
	room, err := b.joinRoomAsPlaceholder(ctx, guildID, channelID, roomID)
	if err != nil {
		return err
	}

	bufferFrames := b.cfg.AudioBufferMs / voice.FrameMs
	if bufferFrames < 3 {
		bufferFrames = 3
	}
	// An audio stall is the connection's fault, not the provider's, so the
	// sender is given the way to rebuild it: a fresh voice gateway and socket,
	// and the channel re-joined.
	reconnect := func(ctx context.Context) (disgovoice.Conn, error) {
		return b.voice.reconnect(ctx, guildID, channelID)
	}
	sender := voice.NewConnSender(conn, bufferFrames, b.logger, b.voice.holdFrames(guildID), reconnect)
	sink := voice.NewSink("ffmpeg", sender, b.logger)
	bitrate := b.cfg.AudioBitrateKbps
	if bitrate <= 0 {
		bitrate = channelBitrateKbps(b.session, channelID)
	}
	sink.SetBitrate(bitrate)
	sink.SetVolume(b.cfg.AudioVolume)
	sink.SetLoudness(b.loudnessOf)
	b.logger.Info("bot: playing into the channel",
		"channel", channelID, "bitrate_kbps", bitrate, "volume", b.cfg.AudioVolume,
		"buffer_ms", bufferFrames*voice.FrameMs)
	participant := client.NewParticipant(room, b.cache, sink, b.logger)
	// The buffer is a delay by design: the tolerance has to sit past it, or
	// every beat corrects the buffer with a seek and the audio tears.
	participant.SetDriftTolerance(int64(bufferFrames)*voice.FrameMs + 2000)
	tracker := newPlayTracker(b.store, roomID, b.logger)
	participant.OnEvent = tracker.event

	ctx, cancel := context.WithCancel(b.ctx)
	run := &participantRun{
		roomID: roomID,
		cancel: cancel,
		done:   make(chan struct{}),
		// The sender's watchdog is a goroutine and a timer, and it is this
		// run's alone: a run that is over closes it, or every join and leave
		// leaves one ticking for the life of the process.
		stopAudio: sender.Close,
	}

	g.mu.Lock()
	g.voiceChannel = channelID
	g.run = run
	g.mu.Unlock()

	// A sender that gave up is a bot sitting silent in the channel while the
	// room plays on: the whole join is rebuilt instead.
	sender.OnGiveUp(func() { b.restartAfterSilence(g, run, guildID, channelID) })

	// How far behind the room the audio actually is: the buffer is a delay by
	// design, and this is the number to watch when it stops feeling like one.
	go func() {
		ticker := time.NewTicker(lagReportEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				local, ok := participant.LocalPosition(context.Background())
				if !ok {
					continue
				}
				b.logger.Debug("bot: room clock and local audio",
					"room_ms", participant.Position(), "local_ms", local,
					"behind_ms", participant.Position()-local)
			}
		}
	}()

	go func() {
		defer close(run.done)
		backoff := participantRetryFloor
		for {
			err := participant.Run(ctx)
			tracker.flush()
			if errors.Is(err, context.Canceled) {
				return // replaced or stopped
			}
			if errors.Is(err, client.ErrRoomClosed) {
				// The room closed under this member - the server's own idle
				// rule, or somebody closing it - and the voice channel is
				// still there. A fresh room for the channel keeps the music
				// going; /leave is how the bot is told to stop.
				b.logger.Info("bot: the room closed; opening a fresh one for this channel",
					"room", roomID, "channel", channelID)
				if err := b.store.ForgetRoom(b.ctx, guildID, channelID); err != nil {
					b.logger.Warn("bot: forgetting a closed room", "error", err)
				}
				go b.reopenAfterClose(g, run, guildID, channelID)
				return
			}
			// A dropped socket is not a closed room: the room is still there
			// and this member was in it (the server's grace may have taken
			// them out while the socket was away), so re-join and follow it
			// again, backing off as failures repeat. Leaving the voice channel
			// here is what a shuffle looked like: one lost socket and the bot
			// walked out of a room that never went anywhere.
			b.logger.Warn("bot: the room follower stopped; rejoining",
				"room", roomID, "error", err, "in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < participantRetryCeiling {
				backoff *= 2
			}
			rejoinErr := b.accounts.withPlaceholder(ctx, func(c *client.Client) error {
				_, err := c.JoinRoom(ctx, roomID)
				return err
			})
			if client.IsNotFound(rejoinErr) {
				// The room closed while the socket was away, but the voice
				// channel did not: reopening a room for it is the fix, and
				// leaving the channel over a room is what dropped the bot out
				// of the call. The restart waits for this follower to finish,
				// since replacing it is how a fresh room gets a fresh player.
				b.logger.Info("bot: the room closed; opening a fresh one for this channel",
					"room", roomID, "channel", channelID)
				go b.reopenAfterClose(g, run, guildID, channelID)
				return
			}
			if rejoinErr != nil {
				b.logger.Warn("bot: could not re-join the room", "room", roomID, "error", rejoinErr)
			} else {
				// The room kept the placeholder and its songs while the socket
				// was away; the ones that played meanwhile are forgotten.
				b.pruneDiscordQueueIn(ctx, roomID)
			}
		}
	}()
	return nil
}

// reopenAfterClose opens a fresh room for the channel once the follower of the
// closed one has finished - but only while that follower is still the guild's
// current one. A /leave, or a join that replaced it, means nobody wants this
// room back, and reopening then is the bot walking back into a channel it
// was told to leave.
func (b *Bot) reopenAfterClose(g *guildState, run *participantRun, guildID, channelID string) {
	<-run.done
	if b.ctx.Err() != nil {
		return
	}
	g.mu.Lock()
	current := g.run
	g.mu.Unlock()
	if current != run {
		return
	}
	if _, err := b.startGuild(b.ctx, guildID, channelID); err != nil {
		b.logger.Warn("bot: could not reopen the room", "channel", channelID, "error", err)
	}
}

// The audio giving up is answered by rebuilding the join a few times, further
// apart each time; past that the bot leaves rather than sit silent in a call.
var (
	audioRestartDelay  = 5 * time.Second
	audioRestartWindow = 5 * time.Minute
)

const audioRestartLimit = 3

// restartAfterSilence rebuilds the guild's voice connection and participant
// once run's audio has given up - while run is still the guild's current one:
// a /leave or a move since then is what the guild wants instead.
func (b *Bot) restartAfterSilence(g *guildState, run *participantRun, guildID, channelID string) {
	g.mu.Lock()
	if g.run != run {
		g.mu.Unlock()
		return
	}
	now := time.Now()
	if now.Sub(g.lastAudioRestart) < audioRestartWindow {
		g.audioRestarts++
	} else {
		g.audioRestarts = 1
	}
	g.lastAudioRestart = now
	tries := g.audioRestarts
	g.run = nil
	g.mu.Unlock()
	run.stop()

	if tries > audioRestartLimit {
		b.logger.Error("bot: the audio keeps failing; leaving the voice channel",
			"guild", guildID, "channel", channelID, "restarts", tries-1)
		b.leaveVoice(b.ctx, guildID)
		return
	}
	b.logger.Warn("bot: the audio gave up; rejoining the voice channel",
		"guild", guildID, "channel", channelID, "attempt", tries)
	b.voice.drop(b.ctx, guildID)
	select {
	case <-b.ctx.Done():
		return
	case <-time.After(audioRestartDelay * time.Duration(tries)):
	}
	g.mu.Lock()
	wanted := g.voiceChannel == channelID
	g.mu.Unlock()
	if !wanted {
		return // left or moved while waiting
	}
	if _, err := b.startGuild(b.ctx, guildID, channelID); err != nil {
		b.logger.Warn("bot: could not rejoin after the audio gave up", "channel", channelID, "error", err)
	}
}

// missingQueued is the rows the room no longer holds, in the order they were
// queued: what a leave cost, and what has to be put back.
func missingQueued(rows []state.Queued, live map[string]string) []state.Queued {
	missing := make([]state.Queued, 0, len(rows))
	for _, row := range rows {
		if _, held := live[row.ItemID]; held {
			continue
		}
		missing = append(missing, row)
	}
	return missing
}

// pruneDiscordQueue forgets the songs this bot queued in a room that the room
// no longer holds: they played, or somebody removed them. Nothing is queued
// again - a room the bot comes back to has kept everything that had not
// played, and putting back what is missing would play those songs twice.
func (b *Bot) pruneDiscordQueue(ctx context.Context, room *client.RoomClient) {
	rows, err := b.store.QueuedForRoom(ctx, room.RoomID)
	if err != nil || len(rows) == 0 {
		return
	}
	snapshot, err := room.Snapshot(ctx)
	if err != nil {
		return
	}
	held := map[string]string{}
	for _, items := range snapshot.Queues {
		for _, item := range items {
			held[item.ID] = ""
		}
	}
	if snapshot.Current != nil {
		held[snapshot.Current.Item.ID] = ""
	}
	gone := missingQueued(rows, held)
	if len(gone) == 0 {
		return
	}
	if err := b.store.ForgetQueued(ctx, room.RoomID, itemIDs(gone)...); err != nil {
		b.logger.Warn("bot: forgetting songs the room no longer holds", "room", room.RoomID, "error", err)
	}
}

// pruneDiscordQueueIn is pruneDiscordQueue for a room the bot is not holding a
// handle to.
func (b *Bot) pruneDiscordQueueIn(ctx context.Context, roomID string) {
	_ = b.accounts.withPlaceholder(ctx, func(c *client.Client) error {
		room, err := c.JoinRoom(ctx, roomID)
		if err != nil {
			return err
		}
		b.pruneDiscordQueue(ctx, room)
		return nil
	})
}

// loudnessOf is what a rendition measured at, in LUFS: the X-Loudness-LUFS
// the server sends with the file, read with a HEAD so nothing is transferred.
// A rendition the server has not measured yet is played as it is, and asked
// about again next time.
func (b *Bot) loudnessOf(ctx context.Context, variantID string) (float64, bool) {
	if known, ok := b.loudness.Load(variantID); ok {
		return known.(float64), true
	}
	var lufs float64
	var known bool
	_ = b.accounts.withPlaceholder(ctx, func(c *client.Client) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.MediaURL(variantID, 0), nil)
		if err != nil {
			return err
		}
		if token := c.Token(); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if raw := resp.Header.Get("X-Loudness-LUFS"); raw != "" {
			if value, err := strconv.ParseFloat(raw, 64); err == nil {
				lufs, known = value, true
			}
		}
		return nil
	})
	if known {
		b.loudness.Store(variantID, lufs)
	}
	return lufs, known
}

// holdPlace tells the room the placeholder's songs stay through any absence,
// Leave included: it holds every Discord user's queue.
func holdPlace(ctx context.Context, room *client.RoomClient) {
	keep := "always"
	_, _ = room.UpdateMember(ctx, client.MemberSettings{Keep: &keep})
}

// channelBitrateKbps is what a voice channel allows, in kbps: Discord caps the
// encoder there, so it is both the ceiling and the target. Zero when the
// channel is not known yet, which the encoder reads as its default.
func channelBitrateKbps(session *discordgo.Session, channelID string) int {
	channel, err := session.State.Channel(channelID)
	if err != nil || channel == nil {
		return 0
	}
	return voiceBitrateKbps(channel.Bitrate)
}

// voiceBitrateKbps clamps a channel bitrate (bits per second) into what Discord
// accepts for voice: 8kbps at the floor, 256kbps at the ceiling.
func voiceBitrateKbps(bitsPerSecond int) int {
	if bitsPerSecond <= 0 {
		return 0
	}
	kbps := bitsPerSecond / 1000
	if kbps < 8 {
		return 8
	}
	if kbps > voice.MaxVoiceBitrateKbps {
		return voice.MaxVoiceBitrateKbps
	}
	return kbps
}

// lagReportEvery is how often the bot says how far behind the room its audio
// is running.
const lagReportEvery = 10 * time.Second

// How long a lost room follower waits before trying again, and how far the
// wait grows when failures repeat.
//
// Both ends are short on purpose: the server's socket grace is ten seconds, so
// a follower that comes back inside it never leaves the room at all. A ten
// second first wait meant the member was removed before the retry, which is the
// bot dropping out of the listening board and hopping back in later. The
// ceiling was thirty, which did the same thing every time failures repeated:
// past the grace the member is removed, and a member who leaves takes their
// queue with them - so the bot came back to a room whose queue had lost every
// song the unlinked users had asked for.
const (
	participantRetryFloor   = time.Second
	participantRetryCeiling = 5 * time.Second
)

// watchVoiceState is called for every voice state change in a guild. A channel
// the bot is in that nobody is left in is a channel to leave - music for an
// empty room is a bot sitting in a call on its own - and the grace covers the
// moment between somebody moving channels and their state update landing.
func (b *Bot) watchVoiceState(guildID string) {
	g := b.guild(guildID)
	g.mu.Lock()
	channelID := g.voiceChannel
	run := g.run
	if channelID == "" || run == nil {
		g.mu.Unlock()
		return
	}
	if b.channelHasListeners(guildID, channelID) {
		if g.emptyTimer != nil {
			g.emptyTimer.Stop()
			g.emptyTimer = nil
		}
		g.mu.Unlock()
		return
	}
	if g.emptyTimer != nil {
		g.mu.Unlock()
		return // already counting down
	}
	g.emptyTimer = time.AfterFunc(emptyChannelGrace, func() {
		g.mu.Lock()
		g.emptyTimer = nil
		channel := g.voiceChannel
		g.mu.Unlock()
		if channel != channelID || b.channelHasListeners(guildID, channel) {
			return
		}
		b.logger.Info("bot: the voice channel emptied; leaving", "channel", channel)
		b.leaveVoice(b.ctx, guildID)
	})
	g.mu.Unlock()
}

// emptyChannelGrace is how long a channel has to stay empty before the bot
// leaves it.
const emptyChannelGrace = 10 * time.Second

// leaveVoice stops the participant, disconnects from the guild's voice and
// ends the channel's room. The room was the call's: with the bot gone nobody
// is hearing it, and a room left standing with songs in it and nobody
// listening is a room that never moves and never closes (Squiddy Squad sat
// that way for a day). Whoever was following it on the web is told it ended;
// /play opens a fresh one.
func (b *Bot) leaveVoice(ctx context.Context, guildID string) {
	g := b.guild(guildID)
	b.stopParticipant(g)
	g.mu.Lock()
	channelID := g.voiceChannel
	g.voiceChannel = ""
	g.mu.Unlock()
	b.voice.close(ctx, guildID)
	// Out of voice in this server: a restart does not bring it back.
	if err := b.store.ClearPresent(ctx, guildID); err != nil {
		b.logger.Warn("bot: could not forget the voice channel", "error", err)
	}
	if channelID != "" {
		b.endRoom(ctx, guildID, channelID)
	}
}

// endRoom ends the room a voice channel has, and forgets it. The placeholder
// made the room, so it is its owner: joining puts it back at the head of the
// room even if somebody stood in while it was away, and the host leaving is
// the room ending for everybody in it.
func (b *Bot) endRoom(ctx context.Context, guildID, channelID string) {
	roomID, ok, err := b.store.RoomFor(ctx, guildID, channelID)
	if err != nil || !ok {
		return
	}
	err = b.accounts.withPlaceholder(ctx, func(c *client.Client) error {
		room, err := c.JoinRoom(ctx, roomID)
		if err != nil {
			return err
		}
		return room.Leave(ctx)
	})
	if err != nil && !client.IsNotFound(err) {
		b.logger.Warn("bot: could not end the channel's room", "room", roomID, "error", err)
	} else {
		b.logger.Info("bot: ended the channel's room", "channel", channelID, "room", roomID)
	}
	if rows, err := b.store.QueuedForRoom(ctx, roomID); err == nil && len(rows) > 0 {
		if err := b.store.ForgetQueued(ctx, roomID, itemIDs(rows)...); err != nil {
			b.logger.Warn("bot: forgetting an ended room's songs", "room", roomID, "error", err)
		}
	}
	if err := b.store.ForgetRoom(ctx, guildID, channelID); err != nil {
		b.logger.Warn("bot: forgetting an ended room", "room", roomID, "error", err)
	}
}

// stopAll ends every participant; the process is going away.
func (b *Bot) stopAll() {
	b.mu.Lock()
	states := make([]*guildState, 0, len(b.guilds))
	for _, g := range b.guilds {
		states = append(states, g)
	}
	b.mu.Unlock()
	for _, g := range states {
		b.stopParticipant(g)
	}
}

// playTracker attributes the placeholder's listens to whoever queued the
// songs. It watches the room's playback events: an item starting begins a
// measurement, a pause stops it, a different item ends it — and the moment
// listened is written under the Discord user recorded at queue time.
type playTracker struct {
	store  *state.Store
	roomID string
	logger *slog.Logger

	mu      sync.Mutex
	current *playedSong
}

type playedSong struct {
	itemID     string
	trackID    string
	discordID  string
	durationMs int64
	startedAt  time.Time
	listened   time.Duration
	paused     bool
}

func newPlayTracker(store *state.Store, roomID string, logger *slog.Logger) *playTracker {
	return &playTracker{store: store, roomID: roomID, logger: logger}
}

// event folds a playback event in; every other event type is nothing to do.
func (t *playTracker) event(ev client.Event) {
	if ev.Type != client.EventPlayback {
		return
	}
	var data client.PlaybackEvent
	if err := ev.DecodeData(&data); err != nil {
		t.logger.Warn("tracker: bad playback event", "error", err)
		return
	}
	t.set(data.Current)
}

// set moves the measurement to whatever the room says is on now.
func (t *playTracker) set(current *client.RoomPlayback) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()

	if t.current != nil && (current == nil || current.Item.ID != t.current.itemID) {
		t.recordLocked(now)
	}
	if current == nil {
		return
	}
	if t.current != nil && t.current.itemID == current.Item.ID {
		// The same song: a pause stops the clock, a resume restarts it.
		if current.Paused && !t.current.paused {
			t.current.listened += now.Sub(t.current.startedAt)
			t.current.paused = true
		} else if !current.Paused && t.current.paused {
			t.current.startedAt = now
			t.current.paused = false
		}
		return
	}

	// The lookup runs off the event loop: a blocked read is a socket the
	// server drops, and the database is shared with the rest of the bot.
	go func(itemID string) {
		owners, err := t.store.QueuedInRoom(context.Background(), t.roomID)
		if err != nil {
			t.logger.Warn("tracker: queue attribution", "error", err)
			return
		}
		t.mu.Lock()
		if t.current != nil && t.current.itemID == itemID {
			t.current.discordID = owners[itemID]
		}
		t.mu.Unlock()
	}(current.Item.ID)
	t.current = &playedSong{
		itemID:     current.Item.ID,
		trackID:    current.Item.TrackID,
		durationMs: current.DurationMs,
		startedAt:  now,
	}
}

// flush writes the measurement in progress, called when the participant ends.
func (t *playTracker) flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recordLocked(time.Now())
}

// recordLocked files one listen. It matches the server's own rule: a listen
// shorter than five seconds is not one, and nothing longer than the song is
// believed.
func (t *playTracker) recordLocked(now time.Time) {
	song := t.current
	t.current = nil
	if song == nil || song.discordID == "" {
		return
	}
	listened := song.listened
	if !song.paused {
		listened += now.Sub(song.startedAt)
	}
	ms := listened.Milliseconds()
	if song.durationMs > 0 && ms > song.durationMs {
		ms = song.durationMs
	}
	if ms < 5_000 {
		return
	}
	// Both writes are off the event loop, like the lookup above.
	go func(song playedSong, ms int64) {
		if err := t.store.RecordPlay(context.Background(), song.discordID, song.trackID, ms, now.UnixMilli()); err != nil {
			t.logger.Warn("tracker: record play", "error", err)
		}
		// The song has been heard, so it is not something a re-join should put
		// back into the queue.
		if err := t.store.ForgetQueued(context.Background(), t.roomID, song.itemID); err != nil {
			t.logger.Warn("tracker: forget a played queue item", "error", err)
		}
	}(*song, ms)
}

// targetRoom is the room a command is about: the one mapped to the invoker's
// voice channel when they are in one, else the room the bot is playing.
func (b *Bot) targetRoom(guildID, userID string) (string, error) {
	if guildID == "" {
		return "", errors.New("this only works in a server")
	}
	if vs, err := b.session.State.VoiceState(guildID, userID); err == nil && vs.ChannelID != "" {
		if roomID, ok, err := b.store.RoomFor(context.Background(), guildID, vs.ChannelID); err == nil && ok {
			return roomID, nil
		}
	}
	g := b.guild(guildID)
	g.mu.Lock()
	run := g.run
	g.mu.Unlock()
	if run != nil {
		return run.roomID, nil
	}
	return "", errors.New("no room here yet — join a voice channel and /join")
}
