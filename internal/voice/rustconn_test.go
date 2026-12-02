package voice

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/disgoorg/disgo/discord"
	botgateway "github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/voice"
	"github.com/disgoorg/snowflake/v2"
)

// TestMain doubles as a fake musoak-voice: run with FAKE_MUSOAK_VOICE set, the
// test binary reads the bot's messages, answers a connect with ready (DAVE
// on) then DAVE ready, reports each audio frame's size on stderr, and ends
// the connection when a frame says "close".
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_MUSOAK_VOICE") != "" {
		fakeVoice()
		return
	}
	os.Exit(m.Run())
}

func fakeVoice() {
	in := bufio.NewReader(os.Stdin)
	out := os.Stdout
	ids := map[uint64]uint64{}
	for {
		var length uint32
		if err := binary.Read(in, binary.BigEndian, &length); err != nil {
			return
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(in, body); err != nil {
			return
		}
		kind, guild, payload := body[0], binary.BigEndian.Uint64(body[1:9]), body[9:]
		say := func(event string, extra string) {
			fmt.Fprintf(out, `{"guild":"%d","id":%d,"event":"%s"%s}`+"\n", guild, ids[guild], event, extra)
		}
		switch kind {
		case msgConnect:
			var params struct {
				ID uint64 `json:"id"`
			}
			_ = json.Unmarshal(payload, &params)
			ids[guild] = params.ID
			say("ready", `,"dave_version":1`)
			say("dave", `,"ready":true`)
		case msgAudio:
			if string(payload) == "close" {
				say("closed", `,"code":4014,"reason":"gone"`)
			} else {
				fmt.Fprintf(os.Stderr, "frame %d\n", len(payload))
			}
		}
	}
}

// stateUpdates records what the conn asks the gateway for.
type stateUpdates struct {
	mu       sync.Mutex
	channels []*snowflake.ID
}

func (s *stateUpdates) update(_ context.Context, _ snowflake.ID, channel *snowflake.ID, _, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels = append(s.channels, channel)
	return nil
}

func (s *stateUpdates) left() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.channels) > 0 && s.channels[len(s.channels)-1] == nil
}

func fakeProcess(t *testing.T) *Process {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_MUSOAK_VOICE", "1")
	process := NewProcess(exe, discardLogger())
	t.Cleanup(process.Close)
	return process
}

func TestARustConnOpensOnceTheSessionAndServerAreKnown(t *testing.T) {
	process := fakeProcess(t)
	updates := &stateUpdates{}
	removed := make(chan struct{})
	guild, user, channel := snowflake.ID(11), snowflake.ID(22), snowflake.ID(33)
	conn := NewRustConn(process, discardLogger())(guild, user, updates.update, func() { close(removed) }).(*RustConn)

	if !conn.Holding() {
		t.Fatal("frames go before the call is up")
	}
	opened := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		opened <- conn.Open(ctx, channel, false, false)
	}()
	// Discord answers the join with both events, in either order.
	endpoint := "voice.example:443"
	time.Sleep(50 * time.Millisecond)
	conn.HandleVoiceServerUpdate(botgateway.EventVoiceServerUpdate{GuildID: guild, Token: "t", Endpoint: &endpoint})
	conn.HandleVoiceStateUpdate(botgateway.EventVoiceStateUpdate{VoiceState: voiceState(guild, user, &channel)})
	if err := <-opened; err != nil {
		t.Fatalf("Open: %v", err)
	}
	waitUntil(t, "DAVE ready", func() bool { return !conn.Holding() })
	if got := conn.ChannelID(); got == nil || *got != channel {
		t.Fatalf("channel = %v", got)
	}

	// The far side ending the connection leaves the channel and drops it from
	// the manager, as disgo's own conn does.
	if err := conn.writeFrame([]byte("close")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-removed:
	case <-time.After(5 * time.Second):
		t.Fatal("the conn was not removed after its connection ended")
	}
	if !updates.left() {
		t.Fatal("the conn did not leave the channel")
	}
	if err := conn.writeFrame([]byte{1}); err == nil {
		t.Fatal("a frame was taken after the connection ended")
	}
}

func voiceState(guild, user snowflake.ID, channel *snowflake.ID) discord.VoiceState {
	return discord.VoiceState{GuildID: guild, UserID: user, ChannelID: channel, SessionID: "s"}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var _ voice.ConnCreateFunc = NewRustConn(nil, nil)
