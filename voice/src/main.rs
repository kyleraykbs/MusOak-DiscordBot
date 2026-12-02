//! musoak-voice: the MusOak Discord bot's voice leg.
//!
//! The bot (Go) keeps Discord's main gateway, the commands, the rooms and
//! ffmpeg, and paces Opus frames at 20ms. This process takes those frames
//! and does the rest of the voice connection: Discord's voice gateway, the
//! UDP socket, transport encryption, and DAVE with `davey`. The bot starts it
//! and talks to it over stdin and stdout (see `ipc`); it exits when the bot
//! closes stdin.

mod connection;
mod dave;
mod ipc;
mod transport;

use std::collections::HashMap;

use tokio::io::AsyncWriteExt;
use tokio::sync::mpsc;
use tracing::{debug, error, warn};
use tracing_subscriber::EnvFilter;

use connection::Request;
use ipc::{Command, Event};

/// Frames waiting for a connection; past this, a stalled connection drops
/// them rather than hold the bot's pipe (the bot sends one every 20ms).
const QUEUE: usize = 64;

/// A running connection, as the reader knows it.
struct Running {
    id: u64,
    requests: mpsc::Sender<Request>,
    full_logged: bool,
}

#[tokio::main(flavor = "multi_thread", worker_threads = 2)]
async fn main() {
    tracing_subscriber::fmt()
        .with_writer(std::io::stderr)
        .with_ansi(false)
        .with_env_filter(
            EnvFilter::try_from_env("MUSOAK_VOICE_LOG").unwrap_or_else(|_| EnvFilter::new("info")),
        )
        .init();
    // TLS for the voice gateway: ring, the one provider built in.
    let _ = rustls::crypto::ring::default_provider().install_default();

    // Every connection's events go out through one writer, a line each.
    let (lines, mut outbox) = mpsc::unbounded_channel::<String>();
    let writer = tokio::spawn(async move {
        let mut stdout = tokio::io::stdout();
        while let Some(line) = outbox.recv().await {
            if stdout.write_all(line.as_bytes()).await.is_err() || stdout.flush().await.is_err() {
                break;
            }
        }
    });

    let mut running: HashMap<u64, Running> = HashMap::new();
    let mut stdin = tokio::io::stdin();
    loop {
        let message = match ipc::read(&mut stdin).await {
            Ok(Some(message)) => message,
            Ok(None) => break,
            Err(error) => {
                error!(%error, "the bot's pipe is broken");
                break;
            }
        };
        let guild = message.guild;
        match message.command {
            Command::Connect(params) => {
                // A new connection replaces the old one, which ends when its
                // requests are dropped.
                let id = params.id;
                let (requests, receiver) = mpsc::channel(QUEUE);
                running.insert(guild, Running { id, requests, full_logged: false });
                let (events, mut reports) = mpsc::unbounded_channel::<Event>();
                let lines = lines.clone();
                tokio::spawn(async move {
                    while let Some(event) = reports.recv().await {
                        let _ = lines.send(ipc::event_line(guild, id, &event));
                    }
                });
                // A connection that panics still ends with Closed, or the bot
                // would wait out its join for nothing.
                let closed = events.clone();
                tokio::spawn(async move {
                    if let Err(error) = tokio::spawn(connection::run(guild, params, receiver, events)).await {
                        error!(guild, %error, "voice: the connection crashed");
                        let _ = closed.send(Event::Closed { code: None, reason: format!("the voice connection crashed: {error}") });
                    }
                });
            }
            Command::Audio(frame) => forward(&mut running, guild, Request::Audio(frame)),
            Command::Speaking(flags) => forward(&mut running, guild, Request::Speaking(flags)),
            Command::Disconnect => {
                if let Some(gone) = running.remove(&guild) {
                    debug!(guild, id = gone.id, "voice: disconnect");
                }
            }
        }
    }
    // The bot is gone: hang every call up, say so, and stop.
    running.clear();
    drop(lines);
    tokio::time::sleep(std::time::Duration::from_millis(200)).await;
    writer.abort();
}

fn forward(running: &mut HashMap<u64, Running>, guild: u64, request: Request) {
    let Some(conn) = running.get_mut(&guild) else {
        return;
    };
    match conn.requests.try_send(request) {
        Ok(()) => conn.full_logged = false,
        Err(mpsc::error::TrySendError::Full(_)) => {
            if !conn.full_logged {
                warn!(guild, "voice: the connection is not keeping up; dropping frames");
                conn.full_logged = true;
            }
        }
        // Ended; its Closed event is on its way to the bot.
        Err(mpsc::error::TrySendError::Closed(_)) => {}
    }
}
