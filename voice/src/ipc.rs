//! The pipe between the Go bot and this process.
//!
//! The bot writes framed messages to stdin, one per command:
//!
//! ```text
//! u32 length (big endian, of everything after it)
//! u8  kind     1 connect, 2 audio, 3 speaking, 4 disconnect
//! u64 guild    (big endian)
//! ... payload  connect: JSON; audio: one Opus frame; speaking: one byte of
//!              flags; disconnect: nothing
//! ```
//!
//! Events go back on stdout as JSON lines, each carrying the guild and the id
//! of the connection it is about (the bot's connect gave it), so an event from
//! a connection that has since been replaced is told apart.

use std::io;

use serde_json::{Value, json};
use tokio::io::{AsyncRead, AsyncReadExt};

pub const CONNECT: u8 = 1;
pub const AUDIO: u8 = 2;
pub const SPEAKING: u8 = 3;
pub const DISCONNECT: u8 = 4;

/// Bigger than any frame or connect; a length past it is a broken pipe.
const MAX_MESSAGE: usize = 1 << 20;
/// Kind and guild.
const HEADER: usize = 9;

/// What a voice connection needs, from the bot's gateway: its own voice
/// state (session) and the guild's voice server (token, endpoint).
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ConnectParams {
    /// The bot's number for this connection, echoed on its events.
    pub id: u64,
    pub channel_id: u64,
    pub user_id: u64,
    pub session_id: String,
    pub token: String,
    pub endpoint: String,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Command {
    Connect(ConnectParams),
    /// One 20ms Opus frame, to go out now.
    Audio(Vec<u8>),
    Speaking(u8),
    Disconnect,
}

#[derive(Debug, PartialEq, Eq)]
pub struct Message {
    pub guild: u64,
    pub command: Command,
}

fn invalid(what: String) -> io::Error {
    io::Error::new(io::ErrorKind::InvalidData, what)
}

fn snowflake(value: &Value, name: &str) -> io::Result<u64> {
    value[name]
        .as_str()
        .and_then(|id| id.parse().ok())
        .or_else(|| value[name].as_u64())
        .ok_or_else(|| invalid(format!("connect without {name}")))
}

fn text(value: &Value, name: &str) -> io::Result<String> {
    value[name]
        .as_str()
        .map(str::to_owned)
        .ok_or_else(|| invalid(format!("connect without {name}")))
}

fn connect_params(payload: &[u8]) -> io::Result<ConnectParams> {
    let value: Value =
        serde_json::from_slice(payload).map_err(|error| invalid(format!("connect: {error}")))?;
    Ok(ConnectParams {
        id: value["id"].as_u64().unwrap_or(0),
        channel_id: snowflake(&value, "channel_id")?,
        user_id: snowflake(&value, "user_id")?,
        session_id: text(&value, "session_id")?,
        token: text(&value, "token")?,
        endpoint: text(&value, "endpoint")?,
    })
}

/// Reads the next message; `None` when the bot closed the pipe.
pub async fn read<R: AsyncRead + Unpin>(input: &mut R) -> io::Result<Option<Message>> {
    let length = match input.read_u32().await {
        Ok(length) => length as usize,
        Err(error) if error.kind() == io::ErrorKind::UnexpectedEof => return Ok(None),
        Err(error) => return Err(error),
    };
    if !(HEADER..=MAX_MESSAGE).contains(&length) {
        return Err(invalid(format!("a message of {length} bytes")));
    }
    let mut body = vec![0; length];
    input.read_exact(&mut body).await?;
    let kind = body[0];
    let guild = u64::from_be_bytes(body[1..HEADER].try_into().expect("eight bytes"));
    let payload = &body[HEADER..];
    let command = match kind {
        CONNECT => Command::Connect(connect_params(payload)?),
        AUDIO => Command::Audio(payload.to_vec()),
        SPEAKING => Command::Speaking(payload.first().copied().unwrap_or(0)),
        DISCONNECT => Command::Disconnect,
        other => return Err(invalid(format!("unknown message kind {other}"))),
    };
    Ok(Some(Message { guild, command }))
}

/// One framed message, as the bot writes it.
#[cfg(test)]
pub fn encode(kind: u8, guild: u64, payload: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(4 + HEADER + payload.len());
    out.extend_from_slice(&((HEADER + payload.len()) as u32).to_be_bytes());
    out.push(kind);
    out.extend_from_slice(&guild.to_be_bytes());
    out.extend_from_slice(payload);
    out
}

/// What a connection tells the bot.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Event {
    /// In the call: frames sent now go out.
    Ready { dave_version: u16 },
    /// Whether frames can be encrypted for the call right now. While not, the
    /// bot holds them rather than have them dropped.
    Dave { ready: bool },
    /// The connection is over; the bot rebuilds it if it still wants it.
    Closed { code: Option<u16>, reason: String },
}

/// The JSON line for `event`.
pub fn event_line(guild: u64, id: u64, event: &Event) -> String {
    let mut value = match event {
        Event::Ready { dave_version } => json!({"event": "ready", "dave_version": dave_version}),
        Event::Dave { ready } => json!({"event": "dave", "ready": ready}),
        Event::Closed { code, reason } => json!({"event": "closed", "code": code, "reason": reason}),
    };
    value["guild"] = json!(guild.to_string());
    value["id"] = json!(id);
    let mut line = value.to_string();
    line.push('\n');
    line
}

#[cfg(test)]
mod tests {
    use super::*;

    async fn read_all(bytes: Vec<u8>) -> Vec<Message> {
        let mut input = bytes.as_slice();
        let mut out = Vec::new();
        while let Some(message) = read(&mut input).await.unwrap() {
            out.push(message);
        }
        out
    }

    #[tokio::test]
    async fn messages_read_back_as_written() {
        let connect = br#"{"id": 3, "channel_id": "22", "user_id": "33", "session_id": "s", "token": "t", "endpoint": "e.discord.media:443"}"#;
        let mut bytes = encode(CONNECT, 11, connect);
        bytes.extend(encode(AUDIO, 11, &[0xF8, 0xFF, 0xFE]));
        bytes.extend(encode(SPEAKING, 11, &[1]));
        bytes.extend(encode(DISCONNECT, 11, &[]));
        let messages = read_all(bytes).await;
        assert_eq!(
            messages,
            [
                Message {
                    guild: 11,
                    command: Command::Connect(ConnectParams {
                        id: 3,
                        channel_id: 22,
                        user_id: 33,
                        session_id: "s".into(),
                        token: "t".into(),
                        endpoint: "e.discord.media:443".into(),
                    }),
                },
                Message { guild: 11, command: Command::Audio(vec![0xF8, 0xFF, 0xFE]) },
                Message { guild: 11, command: Command::Speaking(1) },
                Message { guild: 11, command: Command::Disconnect },
            ]
        );
    }

    #[tokio::test]
    async fn a_closed_pipe_is_the_end_and_a_torn_one_an_error() {
        assert!(read_all(Vec::new()).await.is_empty());
        let mut torn = encode(AUDIO, 1, &[1, 2, 3]);
        torn.truncate(torn.len() - 1);
        assert!(read(&mut torn.as_slice()).await.is_err());
        let mut huge = encode(AUDIO, 1, &[]);
        huge[..4].copy_from_slice(&u32::MAX.to_be_bytes());
        assert!(read(&mut huge.as_slice()).await.is_err());
    }

    #[test]
    fn events_name_their_guild_and_connection() {
        let line = event_line(11, 3, &Event::Closed { code: Some(4014), reason: "gone".into() });
        let value: Value = serde_json::from_str(line.trim_end()).unwrap();
        assert_eq!(value["guild"], "11");
        assert_eq!(value["id"], 3);
        assert_eq!(value["event"], "closed");
        assert_eq!(value["code"], 4014);
    }
}
