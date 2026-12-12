# musoak-discord-bot

A Discord bot for [MusOak](https://github.com/kyleraykbs/MusOak): a **room per
voice channel**, songs queued by **anyone in the server** — linked people
queue as themselves, unlinked people queue under the placeholder **"Discord
Bot"** — and the room's mixed queue streamed into the voice channel.

The bot is a plain client of the musoak SDK, exactly like the CLI: it holds no
playback of its own beyond the `Sink` that puts the room's song on Discord's
voice servers.

|command|what it does|
|---|---|
|`/join [channel]`|Join a voice channel (yours by default) and open its room|
|`/leave`|Leave the voice channel and end its room|
|`/play <query>`|Search and queue the top hit for you (auto-joins your channel)|
|`/search <query>`|Show the top hits without queueing|
|`/playlists`, `/playlist <name>`|List yours, queue one into the room|
|`/queue`, `/now`|What the room will play next, what is on now|
|`/skip`, `/pause`, `/resume`, `/seek <m:ss>`|Room controls|
|`/vote <1-5>`|Score the current song (as yourself — needs a link)|
|`/favorite`, `/favorites`|The current song to your favorites, list them|
|`/link`, `/unlink`, `/whoami`|Your MusOak account|

## How identity works

**Linked users** act as their own musoak account: their queue is theirs, the
listening board shows their name, and playlists/favorites/history are theirs
from the first command.

**Unlinked users** — anyone who has not run `/link` — queue, favorite and
playlist through a shared placeholder account whose display name is
**"Discord Bot"** (that is the name on the room's rows). The bot records who
asked for what, and `/link` **merges** that history onto their account:
playlists (copied in order, name collisions get " (from Discord)"), favorites,
their provider order when they have none, past listens, and the songs still
queued in a room move onto their own queue.

`/link` opens a form; the password signs in once, to the configured server,
and is not kept: the bot keeps only the session. A session lasts while it is
used; when the server ends it (a password change signs everything else out)
the link is dropped and the person is asked to `/link` again.

Only the people in the bot's voice channel can skip, pause, resume, seek,
`/leave`, or move it to another channel; a bot in no channel can be brought
anywhere. Rooms are named "Server · Channel".

## Rooms are voice channels

The first `/join` (or `/play`) in a voice channel opens a musoak room named
after it, and the mapping is remembered. Every member of the server with a
link is a member of the room; the room's mixed queue is what the bot streams.

Discord allows a bot **one voice channel per server**: `/play` from another
channel moves the bot there. Rooms are otherwise ordinary musoak rooms — open
the web UI on the same server and you will see them, queue from search, and
listen along. A room lasts as long as the bot is in its channel: `/leave`, a
move, or the channel emptying ends it, and the next `/play` opens a fresh one.

## Setup

1. **A Discord application.** In the [developer portal](https://discord.com/developers/applications)
   create an application → Bot → copy the token. Invite it to your server with
   the `bot` and `applications.commands` scopes and **Connect** + **Speak** +
   **View Channels** permissions:
   `https://discord.com/oauth2/authorize?client_id=APP_ID&scope=bot%20applications.commands&permissions=3145728`
2. **A musoak account for the placeholder** — a normal account on your
   server, e.g. `musoak-discord-bot`. (If the server has registration closed,
   create it as an admin.)
3. **A config** — the bot writes you one. Run it once with no config and it
   creates a starter at `~/.config/musoak-discord-bot/config.json` (owner-only,
   since the token goes in it), prints where it is, and stops; fill it in and
   start it again. `--config PATH` overrides the path,
   `MUSOAK_DISCORD_BOT_CONFIG` sets it without the flag, and the token may
   instead come from `MUSOAK_DISCORD_TOKEN` so a deployment can keep the secret
   out of the file entirely.

   |key|meaning|
   |---|---|
   |`token`|Discord bot token; `MUSOAK_DISCORD_TOKEN` wins over the file|
   |`serverURL`|the musoak server|
   |`serverPassword`|the server's own password, for a private server; `MUSOAK_SERVER_PASSWORD` wins over the file (NixOS: `serverPasswordFile`)|
   |`guilds`|servers to register commands in. Empty = every server the bot is in, registered the moment it is invited (a global set would take an hour to appear)|
   |`account.username/password`|the placeholder account; `MUSOAK_DISCORD_PASSWORD` wins over the file, like the token|
   |`account.displayName`|defaults to `"Discord Bot"`, pinned on every start|
   |`state`|sqlite path, default `$XDG_DATA_HOME/musoak-discord-bot/state.db` (mode 0600 — it holds session tokens)|
   |`cacheDir`|media cache, default `$XDG_CACHE_HOME/musoak-discord-bot`|
   |`audioBufferMs`|audio queued ahead of the voice connection, default 2000. The bot plays that far behind the room; the follower's drift tolerance sits past it|
   |`audioVolume`|gain before encoding, default 0.125. Music is mastered hot; the encoder has no headroom to give back|
   |`audioBitrateKbps`|encoder bitrate, default 0 = the voice channel's own setting (which is what Discord caps it at)|

   Unknown keys are an error, like musoak's own configs.

   `--verbose` logs the voice handshake and every room event at debug level.
   The three `audio…` keys exist to tune a bad uplink: raising
   `audioBufferMs` buys tolerance for its lag, and the NixOS module below
   exposes them as options.

4. **Run it:**

   ```sh
   nix run .#             # flake wraps ffmpeg onto PATH for you
   # or
   go run ./cmd/musoak-discord-bot --config /path/to/config.json
   ```

   A systemd user unit works like musoak's own:

   ```ini
   [Service]
   ExecStart=%h/.local/bin/musoak-discord-bot --config %h/.config/musoak-discord-bot/config.json
   Environment=MUSOAK_DISCORD_TOKEN=…        # optional: keep the token out of the file
   Environment=MUSOAK_DISCORD_PASSWORD=…     # optional, for the placeholder account
   Restart=on-failure
   ```

   The flake also carries a NixOS module, which writes the config for you and
   keeps neither secret in the store:

   ```nix
   services.musoak-discord-bot = {
     enable = true;
     serverURL = "https://music.example.com";
     tokenFile = config.sops.secrets.discord-token.path;
     account = {
       username = "musoak-discord-bot";
       passwordFile = config.sops.secrets.musoak-bot-password.path;
     };
   };
   ```

   It has options for `guilds`, the placeholder's `displayName`, the three
   `audio…` keys, the service `user`/`group`, the `package`, and
   `extraEnvironment`. `nix/module.nix` is the reference.

## What plays, and when

The audio comes from the SDK's room follower: it keeps the room's next songs
in the media cache as they are queued, plays the cached file with ffmpeg, and
corrects itself to the room's position. A song that is **not** on disk yet is
fetched first, so a first play costs a whole download (the server's provider
fetch, its transcode and probe, then the transfer) before a note sounds.

The server can stream a song it has not downloaded yet (`GET
/api/v1/media/{id}?start=<ms>` with `X-Musoak-Stream`), which is what the CLI
plays from, but the bot does not use it: `pkg/client`'s `Participant` hands its
sink a local file only, and the pinned SDK (see below) has no offset-carrying
`MediaURL`/`MediaStreamInfo` to build a stream leg on. See `agents/NOTES.md`
for what closing that would take.

## Development

```sh
nix develop              # go, gopls, ffmpeg, and a musoakd on PATH
go build ./... && go test ./...
nix flake check           # builds and runs the tests with a pinned musoakd
```

`internal/link`'s contract test spawns a **real musoakd** (`$MUSOAKD`, else
`musoakd` on PATH) and merges an unlinked history end to end; without the
binary it skips, and both the devShell and the flake check provide it. The bot
package's room tests (`internal/bot/rooms_musoakd_test.go`) spawn the same
server through `internal/musoakdtest`, which is where that harness lives.
`internal/voice`'s tests drive the sink with generated Ogg pages, scripted
stand-ins for ffmpeg, and the real ffmpeg when one is present.

The bot depends on `github.com/kyleraykbs/MusOak` by pinned pseudo-version in
`go.mod` (`a23fe10` at the time of writing) — a client of the SDK like any
other, with no `replace` and no vendored copy. The flake's `musoak` input
(`flake.lock`) is only the `musoakd` the contract tests run against, so bump
the pseudo-version and that input together.

## License

GPL-2.0 — it imports musoak's SDK, which is GPL-2.0.
