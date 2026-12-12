package bot

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/kyleraykbs/MusOak-DiscordBot/internal/musoakdtest"
	"github.com/kyleraykbs/MusOak-DiscordBot/internal/state"
)

// queueTracks is what makes an unlinked user's songs theirs: the placeholder
// member holds the items, and the bot remembers which of them this Discord user
// asked for so the merge can move them later. Working out that set used to cost
// a snapshot before the queue call and another after it - the same whole room
// fetched twice, when the room the queue call answers with already says which
// items are this member's.
func TestQueuedItemsAreAttributedWithoutASecondSnapshot(t *testing.T) {
	base := musoakdtest.StartServer(t)
	front, counter := musoakdtest.Recorder(t, base)
	ctx := context.Background()

	ph := musoakdtest.Register(t, front, testPlaceholderUser)
	one := musoakdtest.Import(t, ph, "Alpha Song.wav", 1.2)
	two := musoakdtest.Import(t, ph, "Beta Song.wav", 1.4)
	room, err := ph.CreateRoom(ctx, "Squiddy", "everyone")
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	b := testBot(t, front, store)

	join := "POST /api/v1/rooms/" + room.RoomID + "/join"
	queue := "POST /api/v1/rooms/" + room.RoomID + "/queue"
	read := "GET /api/v1/rooms/" + room.RoomID

	added, err := b.queueTracks(ctx, "discord-1", room.RoomID, []string{one, two})
	if err != nil {
		t.Fatalf("queueTracks: %v", err)
	}
	if added != 2 {
		t.Errorf("added = %d, want 2", added)
	}
	// A second person queues in the same room: what the room answered with is
	// the tail of the placeholder's queue, so the new item is theirs and the
	// first two stay attributed to the first person.
	if added, err = b.queueTracks(ctx, "discord-2", room.RoomID, []string{one}); err != nil {
		t.Fatalf("second queueTracks: %v", err)
	}
	if added != 1 {
		t.Errorf("added = %d, want 1", added)
	}

	// What those two calls cost: a join and a queue each, and no reading of
	// the whole room to work out what changed.
	if got := counter.Count(join); got != 2 {
		t.Errorf("joined the room %d times, want two (one per call)", got)
	}
	if got := counter.Count(queue); got != 2 {
		t.Errorf("queued in %d requests, want two (one per call)", got)
	}
	if got := counter.Count(read); got != 0 {
		t.Errorf("fetched the whole room %d times, want none", got)
	}

	snapshot, err := room.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	queued := snapshot.Queues[room.MemberID]
	if len(queued) != 3 {
		t.Fatalf("the placeholder holds %d items, want 3", len(queued))
	}
	owners, err := store.QueuedInRoom(ctx, room.RoomID)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"discord-1", "discord-1", "discord-2"} {
		if got := owners[queued[i].ID]; got != want {
			t.Errorf("item %d is attributed to %q, want %q", i, got, want)
		}
	}
	if queued[0].TrackID != one || queued[1].TrackID != two || queued[2].TrackID != one {
		t.Errorf("the queue is %v, want the songs in the order they were asked for",
			[]string{queued[0].TrackID, queued[1].TrackID, queued[2].TrackID})
	}
}

// A room the server no longer has - it closed while nobody was in it - is not
// an error to hand a person: the mapping is forgotten, a fresh room is opened
// for the channel, and the songs somebody queued through Discord come with it.
func TestAGoneRoomOpensAFreshOneAndKeepsTheQueue(t *testing.T) {
	base := musoakdtest.StartServer(t)
	ctx := context.Background()

	ph := musoakdtest.Register(t, base, testPlaceholderUser)
	track := musoakdtest.Import(t, ph, "Alpha Song.wav", 1.2)
	room, err := ph.CreateRoom(ctx, "Squiddy", "everyone")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := room.QueueMany(ctx, []string{track}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := room.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Queues[room.MemberID]) != 1 {
		t.Fatalf("the placeholder queued %d items, want 1", len(snapshot.Queues[room.MemberID]))
	}

	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	item := snapshot.Queues[room.MemberID][0]
	if err := store.RememberQueued(ctx, state.Queued{
		RoomID: room.RoomID, ItemID: item.ID, DiscordID: "discord-1", TrackID: track,
	}); err != nil {
		t.Fatal(err)
	}
	// The mapping as it stood while the room was there, and then the room the
	// server no longer has: the last member leaving closes it.
	if err := store.SetRoom(ctx, "g1", "c1", room.RoomID); err != nil {
		t.Fatal(err)
	}
	if err := room.Leave(ctx); err != nil {
		t.Fatal(err)
	}
	b := testBot(t, base, store)

	fresh, err := b.joinRoomAsPlaceholder(ctx, "g1", "c1", room.RoomID)
	if err != nil {
		t.Fatalf("a gone room was handed back as an error: %v", err)
	}
	if fresh.RoomID == "" || fresh.RoomID == room.RoomID {
		t.Fatalf("room = %q, want a fresh one", fresh.RoomID)
	}
	mapped, ok, err := store.RoomFor(ctx, "g1", "c1")
	if err != nil || !ok || mapped != fresh.RoomID {
		t.Errorf("the mapping is (%q, %v, %v), want the fresh room", mapped, ok, err)
	}

	// The song came along: queued in the new room, and still attributed to
	// whoever asked for it.
	after, err := fresh.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	queued := after.Queues[fresh.MemberID]
	if len(queued) != 1 || queued[0].TrackID != track {
		t.Fatalf("the fresh room holds %+v, want the queued song", queued)
	}
	owners, err := store.QueuedInRoom(ctx, fresh.RoomID)
	if err != nil {
		t.Fatal(err)
	}
	if owners[queued[0].ID] != "discord-1" {
		t.Errorf("the carried song is attributed to %q, want discord-1", owners[queued[0].ID])
	}
}

// /play queues before it joins, so with the bot out of the channel the queue is
// what meets a remembered room the server no longer has - after a musoakd
// restart, every one of them. It used to answer "room not found (404)"; the
// song goes into a fresh room for the channel instead.
func TestQueueingIntoAGoneRoomOpensAFreshOne(t *testing.T) {
	base := musoakdtest.StartServer(t)
	ctx := context.Background()
	ph := musoakdtest.Register(t, base, testPlaceholderUser)
	song := musoakdtest.Import(t, ph, "Alpha Song.wav", 1.2)
	room, err := ph.CreateRoom(ctx, "Squiddy", "everyone")
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.SetRoom(ctx, "g1", "c1", room.RoomID); err != nil {
		t.Fatal(err)
	}
	if err := room.Leave(ctx); err != nil { // the last member leaving closes it
		t.Fatal(err)
	}
	b := testBot(t, base, store)

	added, err := b.queueInChannel(ctx, "discord-1", "g1", "c1", room.RoomID, []string{song})
	if err != nil {
		t.Fatalf("queueing into a gone room: %v", err)
	}
	if added != 1 {
		t.Errorf("added %d songs, want 1", added)
	}
	fresh, ok, err := store.RoomFor(ctx, "g1", "c1")
	if err != nil || !ok || fresh == room.RoomID {
		t.Fatalf("the mapping is (%q, %v, %v), want a fresh room", fresh, ok, err)
	}
	joined, err := ph.JoinRoom(ctx, fresh)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := joined.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Queues[joined.MemberID]) != 1 && snap.Current == nil {
		t.Fatalf("the fresh room does not hold the song: %+v", snap)
	}
}

// The bot leaving its voice channel ends the channel's room: nobody hears it
// any more, and a room with songs and nobody listening never closes by itself.
// The next /play opens a fresh one.
func TestTheBotLeavingItsChannelEndsTheRoom(t *testing.T) {
	base := musoakdtest.StartServer(t)
	ctx := context.Background()
	ph := musoakdtest.Register(t, base, testPlaceholderUser)
	song := musoakdtest.Import(t, ph, "Alpha Song.wav", 1.2)
	store, err := state.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	b := testBot(t, base, store)
	const guild, channel = "1341810581988048929", "1514564335521894494"

	roomID, err := b.ensureRoom(ctx, guild, channel)
	if err != nil {
		t.Fatal(err)
	}
	room, err := ph.JoinRoom(ctx, roomID)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := room.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Mode != "speaker" {
		t.Fatalf("the bot's room is %q, want a speaker room (the bot is the speaker)", snap.Mode)
	}
	if _, err := b.queueTracks(ctx, "discord-1", roomID, []string{song}); err != nil {
		t.Fatal(err)
	}

	g := b.guild(guild)
	g.mu.Lock()
	g.voiceChannel = channel
	g.mu.Unlock()
	b.leaveVoice(ctx, guild)

	if _, err := room.Snapshot(ctx); err == nil {
		t.Fatal("the room is still there after the bot left its channel")
	}
	if _, ok, err := store.RoomFor(ctx, guild, channel); err != nil || ok {
		t.Fatalf("the channel still remembers its room (ok=%v, err=%v)", ok, err)
	}
	if rows, err := store.QueuedForRoom(ctx, roomID); err != nil || len(rows) != 0 {
		t.Fatalf("the ended room's songs are still remembered: %v %v", rows, err)
	}
}
