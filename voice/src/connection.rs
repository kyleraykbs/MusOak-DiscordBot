//! One voice connection: Discord's voice gateway, the UDP socket the audio
//! goes out on, and DAVE. The bot paces the frames; each one is sent the
//! moment it arrives.

use std::collections::{HashMap, HashSet};
use std::net::SocketAddr;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use futures_util::stream::{SplitSink, SplitStream};
use futures_util::{SinkExt, StreamExt};
use serde_json::{Value, json};
use tokio::net::{TcpStream, UdpSocket};
use tokio::sync::mpsc;
use tokio_tungstenite::tungstenite::Message;
use tokio_tungstenite::tungstenite::protocol::CloseFrame;
use tokio_tungstenite::{MaybeTlsStream, WebSocketStream};
use tracing::{debug, info, warn};

use crate::dave::{DAVE_PROTOCOL_VERSION, Dave};
use crate::ipc::{ConnectParams, Event};
use crate::transport::{self, Mode};

type Socket = WebSocketStream<MaybeTlsStream<TcpStream>>;
type Write = SplitSink<Socket, Message>;
type Read = SplitStream<Socket>;

const VOICE_VERSION: u8 = 8;
const HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(15);
/// The two-byte UDP keepalive Discord's own clients send, so NAT mappings
/// and the server's state for our SSRC stay alive between songs.
const KEEPALIVE_EVERY: Duration = Duration::from_secs(10);
/// How long the group's encryption may stay unusable while others are in the
/// call before the connection is given up for a fresh one. The bot holds its
/// frames meanwhile, so this is silence, not lost audio.
const DAVE_STUCK_AFTER: Duration = Duration::from_secs(30);
/// One encrypted Opus silence frame: sent once on joining, so the server has
/// a media source for our SSRC before the first song.
const OPUS_SILENCE: [u8; 3] = [0xF8, 0xFF, 0xFE];

/// What the bot asks of a running connection.
#[derive(Debug)]
pub enum Request {
    Audio(Vec<u8>),
    Speaking(u8),
}

/// Runs the connection until the bot drops `requests` or Discord ends it,
/// reporting on `events`. It always ends with a `Closed` event.
pub async fn run(
    guild: u64,
    params: ConnectParams,
    requests: mpsc::Receiver<Request>,
    events: mpsc::UnboundedSender<Event>,
) {
    let (code, reason) = match connect(guild, &params, events.clone()).await {
        Ok(state) => state.serve(requests).await,
        Err(error) => (None, error),
    };
    if !reason.is_empty() {
        warn!(guild, ?code, %reason, "voice connection ended");
    }
    let _ = events.send(Event::Closed { code, reason });
}

struct State {
    guild: u64,
    user_id: u64,
    channel_id: u64,
    write: Write,
    read: Read,
    socket: UdpSocket,
    remote: SocketAddr,
    sender: transport::Sender,
    dave: Option<Dave>,
    /// The protocol version in effect: 0 sends frames as they are.
    dave_version: u16,
    /// Transitions announced and not yet executed, with their versions.
    transitions: HashMap<u16, u16>,
    /// Whether the bot was last told frames can go out.
    reported_ready: Option<bool>,
    /// Since when frames could not be encrypted.
    unready_since: Option<Instant>,
    /// Everyone else in the call.
    others: HashSet<u64>,
    speaking: u8,
    last_binary_seq: u16,
    heartbeat_interval: Duration,
    events: mpsc::UnboundedSender<Event>,
    dropped: u64,
}

fn now_millis() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map_or(0, |since| since.as_millis() as u64)
}

async fn connect(
    guild: u64,
    params: &ConnectParams,
    events: mpsc::UnboundedSender<Event>,
) -> Result<State, String> {
    let endpoint = params
        .endpoint
        .trim_start_matches("wss://")
        .trim_end_matches('/')
        .to_owned();
    let url = format!("wss://{endpoint}/?v={VOICE_VERSION}");
    info!(guild, %endpoint, "voice: connecting");
    let (socket, _) = tokio::time::timeout(HANDSHAKE_TIMEOUT, tokio_tungstenite::connect_async(&url))
        .await
        .map_err(|_| "the voice gateway did not answer".to_owned())?
        .map_err(|error| format!("voice gateway: {error}"))?;
    let (mut write, mut read) = socket.split();

    let hello = wait_for(&mut read, 8, &mut Vec::new(), &mut Vec::new()).await?;
    let heartbeat_interval = Duration::from_millis(
        hello["d"]["heartbeat_interval"]
            .as_f64()
            .ok_or("HELLO without an interval")? as u64,
    );

    send_json(
        &mut write,
        json!({"op": 0, "d": {
            "server_id": guild.to_string(),
            "user_id": params.user_id.to_string(),
            "session_id": params.session_id,
            "token": params.token,
            "max_dave_protocol_version": DAVE_PROTOCOL_VERSION,
        }}),
    )
    .await?;

    // Everything the server says between READY and the session description
    // (who is here, DAVE's opening moves) is kept and handled after it.
    let mut early_json = Vec::new();
    let mut early_binary = Vec::new();
    let ready = wait_for(&mut read, 2, &mut early_json, &mut early_binary).await?;
    let d = &ready["d"];
    let ssrc = d["ssrc"].as_u64().ok_or("READY without an ssrc")? as u32;
    let ip = d["ip"].as_str().ok_or("READY without an ip")?;
    let port = d["port"].as_u64().ok_or("READY without a port")? as u16;
    let modes: Vec<String> = d["modes"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(|mode| mode.as_str().map(str::to_owned))
        .collect();
    let mode = Mode::choose(&modes).ok_or_else(|| format!("no encryption mode we know in {modes:?}"))?;
    let remote: SocketAddr = format!("{ip}:{port}")
        .parse()
        .map_err(|_| format!("a voice server address of {ip}:{port}"))?;

    let socket = UdpSocket::bind(if remote.is_ipv6() { "[::]:0" } else { "0.0.0.0:0" })
        .await
        .map_err(|error| format!("udp: {error}"))?;
    socket
        .send_to(&transport::discovery_request(ssrc), remote)
        .await
        .map_err(|error| format!("ip discovery: {error}"))?;
    let mut answer = [0u8; 74];
    let length = tokio::time::timeout(Duration::from_secs(5), socket.recv(&mut answer))
        .await
        .map_err(|_| "ip discovery got no answer".to_owned())?
        .map_err(|error| format!("ip discovery: {error}"))?;
    let (address, our_port) = transport::discovery_answer(&answer[..length])?;

    send_json(
        &mut write,
        json!({"op": 1, "d": {
            "protocol": "udp",
            "data": {"address": address, "port": our_port, "mode": mode.name()},
        }}),
    )
    .await?;

    let description = wait_for(&mut read, 4, &mut early_json, &mut early_binary).await?;
    let d = &description["d"];
    let key: Vec<u8> = d["secret_key"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(|byte| byte.as_u64().map(|byte| byte as u8))
        .collect();
    let mode = d["mode"].as_str().and_then(Mode::parse).unwrap_or(mode);
    let dave_version = d["dave_protocol_version"].as_u64().unwrap_or(0) as u16;
    let start = now_millis() as u32;
    let sender = transport::Sender::new(mode, &key, ssrc, start)?;

    let mut dave = None;
    if dave_version > 0 {
        let mut session = Dave::new(dave_version, params.user_id, params.channel_id)?;
        send_binary(&mut write, 26, &session.key_package()?).await?;
        dave = Some(session);
    }
    info!(guild, ssrc, mode = mode.name(), dave_version, "voice: connected");

    let mut state = State {
        guild,
        user_id: params.user_id,
        channel_id: params.channel_id,
        write,
        read,
        socket,
        remote,
        sender,
        dave,
        dave_version,
        transitions: HashMap::new(),
        reported_ready: None,
        unready_since: None,
        others: HashSet::new(),
        speaking: 0,
        last_binary_seq: 0,
        heartbeat_interval,
        events,
        dropped: 0,
    };
    for value in early_json {
        state.handle_json(&value).await?;
    }
    for bytes in early_binary {
        state.handle_binary(&bytes).await?;
    }
    // Discord's clients arm the connection like this: a speaking state and
    // one frame of silence, or the server has no media source for the SSRC.
    state.set_speaking(1).await?;
    state.send_frame(&OPUS_SILENCE).await?;
    state.set_speaking(0).await?;
    let _ = state.events.send(Event::Ready { dave_version });
    state.report_ready();
    Ok(state)
}

impl State {
    /// The live loop. Returns the close code and why it ended (empty when the
    /// bot ended it).
    async fn serve(mut self, mut requests: mpsc::Receiver<Request>) -> (Option<u16>, String) {
        let mut heartbeat = tokio::time::interval(self.heartbeat_interval);
        heartbeat.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        let mut keepalive = tokio::time::interval(KEEPALIVE_EVERY);
        keepalive.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        let mut check = tokio::time::interval(Duration::from_secs(1));
        let mut inbound = vec![0u8; 2048];
        loop {
            let result = tokio::select! {
                request = requests.recv() => match request {
                    Some(Request::Audio(frame)) => self.send_frame(&frame).await,
                    Some(Request::Speaking(flags)) => self.set_speaking(flags).await,
                    None => {
                        let _ = self.write.send(Message::Close(None)).await;
                        return (None, String::new());
                    }
                },
                _ = heartbeat.tick() => {
                    let beat = json!({"op": 3, "d": {"t": now_millis(), "seq_ack": self.last_binary_seq}});
                    send_json(&mut self.write, beat).await
                }
                _ = keepalive.tick() => {
                    let _ = self.socket.send_to(&[0x13, 0x37], self.remote).await;
                    Ok(())
                }
                _ = check.tick() => self.check_dave(),
                // Nothing we receive is used; the socket is read so it does not fill.
                _ = self.socket.recv_from(&mut inbound) => Ok(()),
                message = self.read.next() => match message {
                    Some(Ok(Message::Text(text))) => match serde_json::from_str::<Value>(&text) {
                        Ok(value) => self.handle_json(&value).await,
                        Err(_) => Ok(()),
                    },
                    Some(Ok(Message::Binary(bytes))) => self.handle_binary(&bytes).await,
                    Some(Ok(Message::Close(frame))) => {
                        let (code, reason) = close_parts(frame);
                        return (code, format!("the voice server closed the connection: {reason}"));
                    }
                    Some(Ok(_)) => Ok(()),
                    Some(Err(error)) => return (None, format!("the voice connection broke: {error}")),
                    None => return (None, "the voice connection ended".to_owned()),
                },
            };
            if let Err(error) = result {
                return (None, error);
            }
        }
    }

    /// Whether frames can go out now: DAVE is off, or its group key is in.
    fn frames_go(&self) -> bool {
        self.dave_version == 0 || self.dave.as_ref().is_some_and(Dave::is_ready)
    }

    /// Tells the bot when that changes.
    fn report_ready(&mut self) {
        let ready = self.frames_go();
        if self.reported_ready != Some(ready) {
            debug!(guild = self.guild, ready, "voice: DAVE readiness");
            self.reported_ready = Some(ready);
            let _ = self.events.send(Event::Dave { ready });
        }
        if ready {
            self.unready_since = None;
        } else if self.unready_since.is_none() {
            self.unready_since = Some(Instant::now());
        }
    }

    /// Gives up on a call whose encryption never came back while people are
    /// in it to hear the silence.
    fn check_dave(&mut self) -> Result<(), String> {
        match self.unready_since {
            Some(since) if !self.others.is_empty() && since.elapsed() > DAVE_STUCK_AFTER => Err(
                format!("the call's encryption was not ready for {}s", DAVE_STUCK_AFTER.as_secs()),
            ),
            _ => Ok(()),
        }
    }

    async fn send_frame(&mut self, frame: &[u8]) -> Result<(), String> {
        let payload = if self.dave_version == 0 {
            frame.to_vec()
        } else {
            match self.dave.as_mut().map(|dave| dave.encrypt(frame)).transpose()?.flatten() {
                Some(encrypted) => encrypted,
                None => {
                    // The bot holds frames while it was told DAVE is not
                    // ready; these crossed that message.
                    self.dropped += 1;
                    if self.dropped.is_power_of_two() {
                        debug!(guild = self.guild, dropped = self.dropped, "voice: frame dropped, DAVE not ready");
                    }
                    return Ok(());
                }
            }
        };
        let packet = self.sender.packet(&payload)?;
        self.socket
            .send_to(&packet, self.remote)
            .await
            .map_err(|error| format!("udp send: {error}"))?;
        Ok(())
    }

    async fn set_speaking(&mut self, flags: u8) -> Result<(), String> {
        if self.speaking == flags {
            return Ok(());
        }
        self.speaking = flags;
        let ssrc = self.sender.ssrc();
        send_json(&mut self.write, json!({"op": 5, "d": {"speaking": flags, "delay": 0, "ssrc": ssrc}})).await
    }

    async fn handle_json(&mut self, value: &Value) -> Result<(), String> {
        let op = value["op"].as_i64().unwrap_or(-1);
        let d = &value["d"];
        let user = |value: &Value| value.as_str().and_then(|id| id.parse::<u64>().ok());
        match op {
            // Who else is in the call.
            11 => {
                for id in d["user_ids"].as_array().into_iter().flatten() {
                    if let Some(id) = user(id) {
                        self.others.insert(id);
                    }
                }
            }
            13 => {
                if let Some(id) = user(&d["user_id"]) {
                    self.others.remove(&id);
                }
            }
            // DAVE: a transition is coming.
            21 => {
                let transition = d["transition_id"].as_u64().unwrap_or(0) as u16;
                let version = d["protocol_version"].as_u64().unwrap_or(0) as u16;
                if let Some(dave) = &mut self.dave {
                    if version == 0 {
                        dave.set_passthrough(true, 120);
                    }
                    if dave.prepare(transition, version)? {
                        self.transitions.insert(transition, version);
                        self.send_transition_ready(transition).await?;
                    } else {
                        self.dave_version = version;
                    }
                }
            }
            // DAVE: the transition happens now.
            22 => {
                let transition = d["transition_id"].as_u64().unwrap_or(0) as u16;
                if let Some(dave) = &mut self.dave {
                    dave.execute(transition)?;
                }
                if let Some(version) = self.transitions.remove(&transition) {
                    self.dave_version = version;
                }
            }
            // DAVE: a new group (epoch 1) starts; we need a fresh key package.
            24 => {
                let epoch = d["epoch"].as_u64().unwrap_or(0);
                let version = d["protocol_version"].as_u64().unwrap_or(0) as u16;
                if epoch == 1 && version > 0 {
                    match &mut self.dave {
                        Some(dave) => {
                            let package = dave.reinit(version)?;
                            send_binary(&mut self.write, 26, &package).await?;
                        }
                        None => {
                            // DAVE turned on for a call that began without it.
                            let mut dave = Dave::new(version, self.user_id, self.channel_id)?;
                            send_binary(&mut self.write, 26, &dave.key_package()?).await?;
                            self.dave = Some(dave);
                        }
                    }
                }
            }
            6 => {}
            _ => debug!(guild = self.guild, op, "voice: gateway op"),
        }
        self.report_ready();
        Ok(())
    }

    async fn handle_binary(&mut self, bytes: &[u8]) -> Result<(), String> {
        if bytes.len() < 3 {
            return Ok(());
        }
        self.last_binary_seq = u16::from_be_bytes([bytes[0], bytes[1]]);
        let op = bytes[2];
        let body = &bytes[3..];
        let Some(dave) = &mut self.dave else {
            return Ok(());
        };
        match op {
            25 => dave.set_external_sender(body)?,
            27 if !body.is_empty() => match dave.proposals(body[0], &body[1..]) {
                Ok(Some(commit)) => send_binary(&mut self.write, 28, &commit).await?,
                Ok(None) => {}
                Err(error) => warn!(guild = self.guild, %error, "voice: DAVE proposals refused"),
            },
            29 | 30 if body.len() >= 2 => {
                let transition = u16::from_be_bytes([body[0], body[1]]);
                let payload = &body[2..];
                let applied = if op == 29 {
                    dave.commit(transition, payload)
                } else {
                    dave.welcome(transition, payload)
                };
                match applied {
                    Ok(true) => {
                        self.transitions.insert(transition, DAVE_PROTOCOL_VERSION);
                        self.send_transition_ready(transition).await?;
                    }
                    Ok(false) => self.dave_version = DAVE_PROTOCOL_VERSION,
                    Err(error) => {
                        warn!(guild = self.guild, transition, %error, "voice: DAVE commit or welcome unusable; starting over");
                        self.invalid_commit(transition).await?;
                    }
                }
            }
            31 if body.len() >= 2 => {
                let transition = u16::from_be_bytes([body[0], body[1]]);
                self.invalid_commit(transition).await?;
            }
            other => debug!(guild = self.guild, op = other, "voice: binary op"),
        }
        self.report_ready();
        Ok(())
    }

    async fn send_transition_ready(&mut self, transition: u16) -> Result<(), String> {
        send_json(&mut self.write, json!({"op": 23, "d": {"transition_id": transition}})).await
    }

    /// Tells the server a commit or welcome could not be used, and asks back
    /// into the group with a fresh key package.
    async fn invalid_commit(&mut self, transition: u16) -> Result<(), String> {
        send_json(&mut self.write, json!({"op": 31, "d": {"transition_id": transition}})).await?;
        if let Some(dave) = &mut self.dave {
            let package = dave.reinit(DAVE_PROTOCOL_VERSION)?;
            send_binary(&mut self.write, 26, &package).await?;
        }
        Ok(())
    }
}

/// Waits for the JSON op `want`, keeping what else arrives meanwhile.
async fn wait_for(
    read: &mut Read,
    want: i64,
    early_json: &mut Vec<Value>,
    early_binary: &mut Vec<Vec<u8>>,
) -> Result<Value, String> {
    let deadline = tokio::time::Instant::now() + HANDSHAKE_TIMEOUT;
    loop {
        let message = tokio::time::timeout_at(deadline, read.next())
            .await
            .map_err(|_| format!("the voice gateway never sent op {want}"))?;
        match message {
            Some(Ok(Message::Text(text))) => {
                let value: Value =
                    serde_json::from_str(&text).map_err(|error| format!("voice gateway: {error}"))?;
                match value["op"].as_i64() {
                    Some(op) if op == want => return Ok(value),
                    Some(6 | 8) => {}
                    Some(_) => early_json.push(value),
                    None => {}
                }
            }
            Some(Ok(Message::Binary(bytes))) => early_binary.push(bytes.to_vec()),
            Some(Ok(Message::Close(frame))) => {
                let (code, reason) = close_parts(frame);
                return Err(format!("the voice gateway closed ({code:?}): {reason}"));
            }
            Some(Ok(_)) => {}
            Some(Err(error)) => return Err(format!("voice gateway: {error}")),
            None => return Err("the voice gateway hung up".to_owned()),
        }
    }
}

async fn send_json(write: &mut Write, value: Value) -> Result<(), String> {
    write
        .send(Message::Text(value.to_string().into()))
        .await
        .map_err(|error| format!("voice gateway send: {error}"))
}

async fn send_binary(write: &mut Write, op: u8, payload: &[u8]) -> Result<(), String> {
    let mut bytes = Vec::with_capacity(payload.len() + 1);
    bytes.push(op);
    bytes.extend_from_slice(payload);
    write
        .send(Message::Binary(bytes.into()))
        .await
        .map_err(|error| format!("voice gateway send: {error}"))
}

fn close_parts(frame: Option<CloseFrame>) -> (Option<u16>, String) {
    match frame {
        Some(frame) => (Some(frame.code.into()), frame.reason.to_string()),
        None => (None, String::new()),
    }
}
