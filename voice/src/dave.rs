//! DAVE, Discord's end-to-end encryption for calls, with `davey` (the
//! implementation discord.js and discord.py use too). After kubecord's
//! `kc-voice`, which runs it live; this side only sends.

use std::num::NonZeroU16;

use davey::{DaveSession, ProposalsOperationType};
use tracing::{debug, info};

pub use davey::DAVE_PROTOCOL_VERSION;

pub struct Dave {
    session: DaveSession,
    user_id: u64,
    channel_id: u64,
}

impl Dave {
    pub fn new(version: u16, user_id: u64, channel_id: u64) -> Result<Self, String> {
        let version = NonZeroU16::new(version).ok_or("DAVE version 0")?;
        let session = DaveSession::new(version, user_id, channel_id, None)
            .map_err(|error| format!("DAVE init: {error}"))?;
        Ok(Self {
            session,
            user_id,
            channel_id,
        })
    }

    /// Whether frames can be encrypted for the group now.
    pub fn is_ready(&self) -> bool {
        self.session.is_ready()
    }

    pub fn key_package(&mut self) -> Result<Vec<u8>, String> {
        self.session
            .create_key_package()
            .map_err(|error| format!("DAVE key package: {error}"))
    }

    pub fn set_external_sender(&mut self, data: &[u8]) -> Result<(), String> {
        self.session
            .set_external_sender(data)
            .map_err(|error| format!("DAVE external sender: {error}"))
    }

    /// Takes the voice server's proposals; returns the commit (and welcome)
    /// to send back, if they call for one.
    pub fn proposals(&mut self, operation: u8, data: &[u8]) -> Result<Option<Vec<u8>>, String> {
        let operation = match operation {
            0 => ProposalsOperationType::APPEND,
            1 => ProposalsOperationType::REVOKE,
            other => return Err(format!("unknown proposal operation {other}")),
        };
        // The voice server is the group's authenticated delivery service; it
        // may propose someone before their CLIENT_CONNECT, so no roster check.
        let Some(result) = self
            .session
            .process_proposals(operation, data, None)
            .map_err(|error| format!("DAVE proposals: {error}"))?
        else {
            return Ok(None);
        };
        let mut out = result.commit;
        if let Some(welcome) = result.welcome {
            out.extend_from_slice(&welcome);
        }
        debug!(size = out.len(), "DAVE commit made");
        Ok(Some(out))
    }

    /// A commit the voice server announced (ours or another member's).
    /// Returns whether the server wants a transition-ready answer.
    pub fn commit(&mut self, transition_id: u16, commit: &[u8]) -> Result<bool, String> {
        self.session
            .process_commit(commit)
            .map_err(|error| format!("DAVE commit: {error}"))?;
        info!(transition_id, "DAVE commit applied");
        self.prepare(transition_id, DAVE_PROTOCOL_VERSION)
    }

    /// The welcome into an existing group. Returns whether the server wants a
    /// transition-ready answer.
    pub fn welcome(&mut self, transition_id: u16, welcome: &[u8]) -> Result<bool, String> {
        self.session
            .process_welcome(welcome, None)
            .map_err(|error| format!("DAVE welcome: {error}"))?;
        info!(transition_id, "DAVE welcome applied");
        self.prepare(transition_id, DAVE_PROTOCOL_VERSION)
    }

    /// Prepares a transition; returns whether the server waits on our ready.
    /// Transition 0 takes effect at once.
    pub fn prepare(&mut self, transition_id: u16, protocol_version: u16) -> Result<bool, String> {
        self.session
            .prepare_transition(transition_id, protocol_version)
            .map_err(|error| format!("DAVE prepare: {error}"))?;
        Ok(transition_id != 0)
    }

    pub fn execute(&mut self, transition_id: u16) -> Result<(), String> {
        self.session
            .execute_transition(transition_id)
            .map(|_| ())
            .map_err(|error| format!("DAVE execute: {error}"))
    }

    /// Starts over with a fresh key package, after an epoch reset or a commit
    /// or welcome that could not be used.
    pub fn reinit(&mut self, protocol_version: u16) -> Result<Vec<u8>, String> {
        let version = NonZeroU16::new(protocol_version).ok_or("DAVE version 0")?;
        self.session
            .reinit(version, self.user_id, self.channel_id, None)
            .map_err(|error| format!("DAVE reinit: {error}"))?;
        self.key_package()
    }

    pub fn set_passthrough(&mut self, enabled: bool, expiry_seconds: u32) {
        self.session.set_passthrough_mode(enabled, Some(expiry_seconds));
    }

    /// One Opus frame, encrypted for the group; `None` while there is no
    /// group key to encrypt with.
    pub fn encrypt(&mut self, frame: &[u8]) -> Result<Option<Vec<u8>>, String> {
        if !self.session.is_ready() {
            return Ok(None);
        }
        self.session
            .encrypt_opus(frame)
            .map(|frame| Some(frame.into_owned()))
            .map_err(|error| format!("DAVE encrypt: {error}"))
    }
}
