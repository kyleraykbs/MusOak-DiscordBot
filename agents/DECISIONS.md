# DECISIONS

## 2026-12-17 A restart returns only to the channel the bot was in
- Decision: the state keeps the one voice channel the bot is in per server
  (`present`): set when a join succeeds, cleared by `leaveVoice` (and so by
  /leave, an empty channel, a move), kept when the process stops. On
  GuildCreate the bot rejoins that channel if somebody is in it, and nothing
  else. The room mappings no longer say where to go.
- Why: it rejoined every channel it ever had a room for that had somebody in
  it; on a redeploy it walked in on Jeremy listening to his own music in a
  channel it had played in hours before. Mappings from before 2026-12-11
  (when leaving stopped forgetting them) made that likely.
- Reversible: yes

## 2026-12-16 The bot levels songs and crossfades in ffmpeg
- Decision: each song is played at the volume times `LevelGain` of its
  loudness, which the bot reads from the server's `X-Loudness-LUFS` with a HEAD
  on the media URL (`loudnessOf`, cached per variant) and levels to -9 LUFS:
  the loudness `DefaultVolume` was tuned against, so a typical song is as loud
  as before. A song the room replaces with 1-14.5s of it left (MusOak rooms now
  start their next song a crossfade early) leaves a tail; the next Play's first
  ffmpeg run mixes that file from where its run stopped reading, fading out,
  with the new song fading in (`crossfadeArgs`, equal power, then the same
  limiter). A skip mid-song, a Stop, or a Play more than 3s later is a cut.
- Why: Kyle asked for levelling and crossfades everywhere, the bot included.
  The bot cannot see the room's crossfade setting through the pinned client,
  and does not need to: what is left of the song when it is replaced is the
  crossfade, less the buffer the bot holds anyway.
- Reversible: yes

## 2026-12-11 The bot leaving a channel ends its room
- Decision: `leaveVoice` (/leave, the channel emptying, the audio giving up)
  and a move to another channel end the channel's room (`endRoom`): the
  placeholder joins, which makes it host again as the room's owner, and leaves,
  which ends a host's room. The mapping and the queued rows go with it. This
  reverses the 2026-12-01 "placeholder never leaves a room".
- Why: Kyle: "if the discord bot leaves the vc it should stop the room". A
  room left standing with Discord users' songs and nobody listening never
  advances and so never closes; Squiddy Squad sat that way from 01:17 on
  2026-12-10 until it was noticed.
- Reversible: yes

## 2026-12-09 The bot's rooms are speaker rooms
- Decision: the rooms the bot creates are `mode: speaker` (`client.ModeSpeaker`),
  so web listeners start "in the room with the speaker" (muted) and can switch
  to somewhere else. This replaces `mode: remote` from 2026-12-01.
- Why: Kyle: "The default should be in the room with the speaker for bot
  created rooms". The bot is the speaker for everybody in the voice channel;
  a remote room started web listeners playing it a second time.

## 2026-12-02 The voice leg runs in Rust (musoak-voice, with davey)
- Decision: each guild's voice connection is a `voice.RustConn` (disgo's
  `voice.Conn` interface, made by the manager's conn create func) backed by
  `musoak-voice` (`voice/`, Rust): the voice gateway, UDP, the rtpsize AEAD
  and DAVE with `davey`. One process for the bot, spoken to over stdin
  (framed connect/audio/speaking/disconnect) and stdout (JSON events tagged
  with the connection's id). Go keeps discordgo, the commands, rooms,
  ffmpeg, the buffer and the steady 20ms clock; frames go out the moment
  Rust gets them. The DAVE hold now asks `RustConn.Holding` (Rust reports
  when frames cannot be encrypted). A call whose DAVE is not ready for 30s
  with others in it is ended from Rust, and the existing watchdog rebuilds
  it. dave-go is gone from go.mod. The package wraps `musoak-voice` onto the
  bot's PATH (`MUSOAK_VOICE_BIN` overrides).
- Why: dave-go v0.5.1 (its newest release) left every join's second commit
  unconfirmed on 2026-12-02, and its recovery never got the epoch back.
  davey is the DAVE implementation discord.js and discord.py use, and
  kubecord's `kc-voice` (whose handshake this follows) runs it live. Kyle
  chose the voice leg only, not a whole-bot rewrite.
- Reversible: yes - the conn create func is the one switch back to disgo's
  own connection.

## 2026-12-02 Back to dave-go's own DAVE recovery; its handshake always logged
- Decision: no `WithRecoveryTimeout` (dave-go's 15s default again) and no
  rebuild on a degraded DAVE session (`daveBroken` gone; `ConnSender.WatchHealth`
  is left unused). dave-go logs through its own debug-level logger, minus its
  per-frame line.
- Why: from 2026-12-02 05:12 every join had its second commit go unconfirmed;
  5s recoveries never got the epoch back and the 12s rebuild then left and
  rejoined the channel over and over. Kyle wants the DAVE leg moved to Rust
  (davey); until then the handshake log is the evidence.

## 2026-12-01 A call with broken DAVE is rebuilt; commits wait 5s, not 15s
- Decision: the ConnSender watchdog asks `voiceHub.daveBroken` each tick, and
  rebuilds the connection when the guild's DAVE session has been degraded
  (`State().DegradedSince`) for over `daveBrokenAfter` (12s). DAVE sessions use
  `WithRecoveryTimeout(5s)`. The steady sender's first frame of a run waits up
  to 1s for its speaking flag to go out.
- Why: Kyle heard nothing after a join at 07:22. Discord never confirmed the
  bot's commit, dave-go's recovery failed three times and logged "a full voice
  reconnect is required", and nothing acted on it, so frames went out under
  keys no listener had. The 15s commit timeout was also the slow start on every
  join where the commit went unconfirmed (07:14 as well).

## 2026-12-01 The bot sends audio on its own steady clock
- Decision: voice connections use `voice.NewSteadySender`
  (`WithConnAudioSenderCreateFunc`) instead of disgo's sender. Frame n is due
  at start + n*20ms on the monotonic clock; a late frame goes at once and the
  rest catch up while the lag is under `maxCatchUp` (200ms), and a longer stall
  restarts the schedule rather than bursting. The speaking flag goes out on its
  own goroutine. The ConnSender watchdog no longer takes the tick in which a
  DAVE hold ended for a stall.
- Why: Kyle said the bot "gets a lil laggy". disgo's sender restarts its clock
  after any frame 40ms late and makes the speaking websocket write inside the
  loop, so each hiccup was time lost for good. The bot fell behind the room
  until a drift seek (a skip) caught it up. The log also showed the watchdog
  restarting the sender the moment a 15s DAVE hold ended.

## 2026-12-01 Control is for the bot's channel; links keep only a session
- Decision: skip, pause, resume, seek and /leave are for people in the bot's
  voice channel (`mayControl`), and /join, /play, /search and /playlist cannot
  pull the bot out of a channel unless the person is in it (`mayMoveTo`); a bot
  in no channel can be brought anywhere. Rooms are named "Server · Channel"
  (`roomName`). /link keeps only the session token: the password column is
  always '' and old ones are wiped (and vacuumed) on open; a session the
  server ended drops the link with "`/link` again" (`ErrSessionEnded`). The
  server treats an unknown token as nobody signed in rather than refusing it,
  so a linked session is confirmed with `Me` every `linkCheckEvery` (5 min);
  a 401 that the placeholder also gets is the bot's server password, and
  drops nobody. Every MusOak client comes from `accounts.client`, carrying
  `serverPassword` (`MUSOAK_SERVER_PASSWORD`, module `serverPasswordFile`).
  DAVE sessions are per guild (a conn create hook keys them). A sender that
  gives up calls `OnGiveUp`, and the guild's join is rebuilt after 5 s × the
  attempt, up to 3 within 5 minutes, then the bot leaves the channel. The
  restart rejoin runs per guild once its state (voice states) is in - from
  Open for those already in, and from GuildCreate for the rest - once per
  server per start.
- Why: Kyle chose all of these after the 2026-12-01 audit ("only people in the
  bot's voice channel can control/move it", "name rooms server channel",
  "storing the password is really bad ... lets do tokens"), and asked for an
  optional server-wide password on MusOak.

## 2026-12-01 The placeholder never leaves a room; the bot's rooms are remote
- Decision: the bot no longer calls Leave as the placeholder when it leaves a
  voice channel (`leaveVoice`): it closes its connection and the server shows
  it away. Rooms it creates are `mode: remote` (`CreateRoomWith`), and the
  placeholder sets `keep: always` on every create and join (`holdPlace`), so the
  songs it holds for Discord users keep their turns through any absence.
  Rejoining a room that still exists only forgets queued rows the room no
  longer holds (`pruneDiscordQueue`); re-queueing (`restoreDiscordQueue`) is
  kept for carrying rows into a fresh room after one closed. The dead
  `restoreQueued` (it compared the store with itself) is gone. A room-closed
  reopen happens only while that follower is still the guild's current one
  (`reopenAfterClose`), so a /leave racing a close does not walk the bot back
  in. A voice join that fails is hung up and dropped from the manager. Replies
  carry no mentions. The MusOak dependency and the dev shell's musoakd follow
  MusOak main; the test harness lets its server import from the test's temp
  folders (`media.importDirs`).
- Why: MusOak (2026-12-01) made a host's Leave end the room for everybody and
  stopped removing members who lose their connection; the placeholder made
  every room, so the bot's /leave and its empty-channel leave were ending rooms
  web listeners were in. Kyle asked for the bot's rooms to be "everyone on
  their own device" and for an audit; these are its confirmed bugs.
- Open at the time: control, room names, DAVE, the silent sender, restart
  rejoin, and the kept /link password - settled in the next entry.

## 2026-10-14 Audio consistency stays in Go; no Python rewrite
- Decision: the audio-inconsistency work targets the existing Go pipeline
  (`internal/voice`, `internal/bot/voice.go`); a Python rewrite is rejected.
- Why: every observed defect is timing/lifecycle (a frame provider that dies
  silently, a watchdog that cannot escalate, buffer drains on seek, DAVE
  epoch holds, room-event resync churn). ffmpeg and the 20ms wire pacing are
  the same in any language, and the buffer already decouples production from
  the wire, so the language is not the variable. A rewrite would also drop
  dave-go (pure Go, no cgo) and redo the mycelion NixOS module, clan secrets
  and tag.
- Reversible: yes

## 2026-10-15 A stalled voice connection is rebuilt, not re-installed into
- Decision: `ConnSender` takes a `reconnect` hook and escalates to a rebuilt
  connection (Close + RemoveConn + open = fresh gateway, UDP socket, DAVE
  session, and a re-join) after `giveUpAfter` (5) stalled ticks, at most
  `rebuildLimit` (2) times, one bounded by `reconnectTimeout` (15s), then it
  gives up on the audio and fails `Send`.
- Why: disgo's voice conn closes and unregisters itself when its voice gateway
  drops, so re-installing a frame provider can never fix it — which is what the
  watchdog did every 4s forever, because one frame per install counted as
  progress. A stall is detected in ~10s and healed in ~1s in the normal case.
- Reversible: yes

## 2026-10-15 A seek to the current position is a no-op
- Decision: `Sink.Seek` returns without doing anything when the target is
  within one 20ms frame of `PositionMs`.
- Why: a seek costs an ffmpeg kill, a relaunch, a drain and a refill; for a
  position the listener is already at, that is a hiccup for nothing. The
  follower's drift correction never lands there (it only seeks past the
  tolerance), so this is for the room's controls.
- Reversible: yes

## 2026-10-15 A join is bounded, and its audio leg goes with the run
- Decision: `startGuild` wraps the whole join (room lookup/creation, Discord's
  voice handshake, the placeholder's room membership) in `voiceJoinTimeout`
  (20s, a var so a test can shorten it), and `participantRun` carries a
  `stopAudio` that `stop()` calls once the run's loop has left. `Bot.Close`
  closes the voice manager as well, under `shutdownGrace`.
- Why: three separate ways the bot could not come back from a stuck network
  leg. (1) `voiceHub.open` and `joinRoomAsPlaceholder` were handed the service
  lifetime, so `/join` and `/play` waited forever on a voice gateway or a
  musoak server that never answered — and the half-built connection stayed in
  the manager, so the retry joined the same dead one. (2) Every join and leave
  built a fresh `ConnSender` whose watchdog goroutine ticked a timer every two
  seconds for the life of the process: nothing ever closed it, because closing
  it is not `Sink.Stop`'s job (the sink must survive a track change). (3)
  Shutdown stopped the participants and closed the Discord gateway but left the
  voice connections up, so the bot sat in the channel until Discord timed it
  out and its voice gateway and UDP socket were never hung up.
- Reversible: yes

## 2026-10-15 Attribute a queue call from the room it answers with
- Decision: `queueTracks` records attribution from the `QueueMany` response —
  the items it added are the tail of the placeholder member's own queue, one
  batch at a time (`client.MaxQueueBatch`) — instead of snapshotting the room
  before and after the call.
- Why: the room a queue call answers with is the state after that call, so the
  pre-call snapshot was a whole-room fetch for information already in hand, and
  the post-call one a second. Two fewer round trips per song an unlinked person
  queues, and the attribution is exact under concurrent queueing: items someone
  else added arrive before ours in the response, never between our own items.
- Reversible: yes

## 2026-10-15 The wait for a first play stays, and why
- Decision: the bot keeps playing from the SDK's cache; streaming a song the
  server has not downloaded is left to the SDK (`agents/NOTES.md` has the
  evidence and what closing it would take).
- Why: a bot-side stream leg means a second room follower in this repo, and the
  pinned SDK (`a23fe10`) has no offset-carrying `MediaURL` to stream mid-song
  with, so the fix cannot be written correctly here yet. It is a dependency and
  an SDK decision, not a defect in this repo's playback path.
- Reversible: yes
## 2026-11-24 A seek keeps the old queue until the new run has a second in hand
- Decision: after a seek the play loop reads at least `seekLeadPackets` (50,
  one second) from the new ffmpeg before it drains the old position's queue;
  `fill` still blocks only for the first packet. `ConnSender` no longer counts
  empty pulls as "ran dry" before its first frame has played.
- Why: on a loaded machine a fresh ffmpeg hands over a packet or two and then
  lags; trading two to three seconds of queued audio for those left the wire
  silent right after the seek. The old queue plays while the second is read,
  so the wait is inaudible. Empty pulls before a track's first frame are the
  start being awaited, not a gap, and were tripping the dry warning (and
  `TestWithRealFFmpegASeekKeepsTheWireFed`, which failed in mycelion's build
  under load). Under all cores busy that test went from 10/10 failures to
  0/10; either change alone still failed.
- Reversible: yes
