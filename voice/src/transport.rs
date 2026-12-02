//! RTP packets and Discord's `rtpsize` AEAD transport encryption, send side
//! only (after kubecord's `kc-voice`, which runs these against Discord).

use aes_gcm::Aes256Gcm;
use aes_gcm::aead::{Aead, KeyInit, Payload};
use chacha20poly1305::XChaCha20Poly1305;

/// The payload type Discord gives Opus.
pub const PT_OPUS: u8 = 120;
pub const HEADER_LEN: usize = 12;
/// RTP clock ticks in one 20ms Opus frame (48kHz).
pub const FRAME_TICKS: u32 = 960;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Mode {
    Aes256GcmRtpsize,
    XChaCha20Poly1305Rtpsize,
}

impl Mode {
    pub fn parse(name: &str) -> Option<Self> {
        match name {
            "aead_aes256_gcm_rtpsize" => Some(Self::Aes256GcmRtpsize),
            "aead_xchacha20_poly1305_rtpsize" => Some(Self::XChaCha20Poly1305Rtpsize),
            _ => None,
        }
    }

    pub fn name(self) -> &'static str {
        match self {
            Self::Aes256GcmRtpsize => "aead_aes256_gcm_rtpsize",
            Self::XChaCha20Poly1305Rtpsize => "aead_xchacha20_poly1305_rtpsize",
        }
    }

    /// The mode to ask for from the server's list: AES-GCM when offered (what
    /// Discord prefers), else XChaCha20.
    pub fn choose(offered: &[String]) -> Option<Self> {
        let offered: Vec<Self> = offered.iter().filter_map(|name| Self::parse(name)).collect();
        offered
            .iter()
            .copied()
            .find(|mode| *mode == Self::Aes256GcmRtpsize)
            .or_else(|| offered.first().copied())
    }
}

enum Cipher {
    Aes(Box<Aes256Gcm>),
    XChaCha(Box<XChaCha20Poly1305>),
}

/// The send side of one connection's media: its SSRC, sequence, timestamp
/// and the session's key.
pub struct Sender {
    cipher: Cipher,
    ssrc: u32,
    sequence: u16,
    timestamp: u32,
    nonce: u32,
}

impl Sender {
    pub fn new(mode: Mode, key: &[u8], ssrc: u32, start: u32) -> Result<Self, String> {
        let cipher = match mode {
            Mode::Aes256GcmRtpsize => Cipher::Aes(Box::new(
                Aes256Gcm::new_from_slice(key).map_err(|_| format!("a {}-byte key", key.len()))?,
            )),
            Mode::XChaCha20Poly1305Rtpsize => Cipher::XChaCha(Box::new(
                XChaCha20Poly1305::new_from_slice(key)
                    .map_err(|_| format!("a {}-byte key", key.len()))?,
            )),
        };
        Ok(Self {
            cipher,
            ssrc,
            sequence: start as u16,
            timestamp: start,
            nonce: 0,
        })
    }

    pub fn ssrc(&self) -> u32 {
        self.ssrc
    }

    /// The packet for one Opus frame (DAVE-encrypted already, when the call
    /// uses DAVE): RTP header in the clear and authenticated, the frame
    /// encrypted, then the four-byte nonce counter. The next frame follows it
    /// 20ms later on the RTP clock.
    pub fn packet(&mut self, frame: &[u8]) -> Result<Vec<u8>, String> {
        let header = header(self.sequence, self.timestamp, self.ssrc);
        self.sequence = self.sequence.wrapping_add(1);
        self.timestamp = self.timestamp.wrapping_add(FRAME_TICKS);
        self.nonce = self.nonce.wrapping_add(1);
        let mut nonce = [0u8; 24];
        nonce[..4].copy_from_slice(&self.nonce.to_be_bytes());
        let payload = Payload { msg: frame, aad: &header };
        let sealed = match &self.cipher {
            Cipher::Aes(cipher) => cipher.encrypt(aes_gcm::Nonce::from_slice(&nonce[..12]), payload),
            Cipher::XChaCha(cipher) => {
                cipher.encrypt(chacha20poly1305::XNonce::from_slice(&nonce), payload)
            }
        }
        .map_err(|_| "the frame could not be encrypted".to_owned())?;
        let mut packet = Vec::with_capacity(HEADER_LEN + sealed.len() + 4);
        packet.extend_from_slice(&header);
        packet.extend_from_slice(&sealed);
        packet.extend_from_slice(&nonce[..4]);
        Ok(packet)
    }
}

pub fn header(sequence: u16, timestamp: u32, ssrc: u32) -> [u8; HEADER_LEN] {
    let mut header = [0u8; HEADER_LEN];
    header[0] = 0x80;
    header[1] = PT_OPUS;
    header[2..4].copy_from_slice(&sequence.to_be_bytes());
    header[4..8].copy_from_slice(&timestamp.to_be_bytes());
    header[8..12].copy_from_slice(&ssrc.to_be_bytes());
    header
}

/// The 74-byte IP discovery request for `ssrc`.
pub fn discovery_request(ssrc: u32) -> [u8; 74] {
    let mut packet = [0u8; 74];
    packet[0..2].copy_from_slice(&1u16.to_be_bytes());
    packet[2..4].copy_from_slice(&70u16.to_be_bytes());
    packet[4..8].copy_from_slice(&ssrc.to_be_bytes());
    packet
}

/// Our address as the voice server sees it, from its discovery answer.
pub fn discovery_answer(answer: &[u8]) -> Result<(String, u16), String> {
    if answer.len() < 74 {
        return Err(format!("a {}-byte discovery answer", answer.len()));
    }
    let end = answer[8..72]
        .iter()
        .position(|byte| *byte == 0)
        .map_or(72, |position| position + 8);
    let address = std::str::from_utf8(&answer[8..end])
        .map_err(|_| "a discovery answer that is not text".to_owned())?;
    Ok((address.to_owned(), u16::from_be_bytes([answer[72], answer[73]])))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn aes_gcm_is_chosen_when_offered() {
        let offered = |names: &[&str]| names.iter().map(|name| name.to_string()).collect::<Vec<_>>();
        assert_eq!(
            Mode::choose(&offered(&["aead_xchacha20_poly1305_rtpsize", "aead_aes256_gcm_rtpsize"])),
            Some(Mode::Aes256GcmRtpsize)
        );
        assert_eq!(
            Mode::choose(&offered(&["xsalsa20_poly1305", "aead_xchacha20_poly1305_rtpsize"])),
            Some(Mode::XChaCha20Poly1305Rtpsize)
        );
        assert_eq!(Mode::choose(&offered(&["xsalsa20_poly1305"])), None);
    }

    #[test]
    fn packets_carry_a_clear_header_and_a_nonce_and_decrypt() {
        let key = [7u8; 32];
        for mode in [Mode::Aes256GcmRtpsize, Mode::XChaCha20Poly1305Rtpsize] {
            let mut sender = Sender::new(mode, &key, 0xABCD, 1000).unwrap();
            let first = sender.packet(&[1, 2, 3]).unwrap();
            let second = sender.packet(&[4, 5, 6]).unwrap();
            assert_eq!(&first[..HEADER_LEN], &header(1000, 1000, 0xABCD));
            assert_eq!(&second[..HEADER_LEN], &header(1001, 1000 + FRAME_TICKS, 0xABCD));
            // Header, three bytes of frame, a 16-byte tag, the nonce.
            assert_eq!(first.len(), HEADER_LEN + 3 + 16 + 4);
            assert_eq!(&first[first.len() - 4..], &1u32.to_be_bytes());
            assert_eq!(&second[second.len() - 4..], &2u32.to_be_bytes());

            let mut nonce = [0u8; 24];
            nonce[..4].copy_from_slice(&second[second.len() - 4..]);
            let payload = Payload {
                msg: &second[HEADER_LEN..second.len() - 4],
                aad: &second[..HEADER_LEN],
            };
            let opened = match mode {
                Mode::Aes256GcmRtpsize => Aes256Gcm::new_from_slice(&key)
                    .unwrap()
                    .decrypt(aes_gcm::Nonce::from_slice(&nonce[..12]), payload),
                Mode::XChaCha20Poly1305Rtpsize => XChaCha20Poly1305::new_from_slice(&key)
                    .unwrap()
                    .decrypt(chacha20poly1305::XNonce::from_slice(&nonce), payload),
            };
            assert_eq!(opened.unwrap(), [4, 5, 6]);
        }
    }

    #[test]
    fn the_discovery_answer_gives_our_address() {
        let mut answer = [0u8; 74];
        answer[8..19].copy_from_slice(b"203.0.113.9");
        answer[72..74].copy_from_slice(&50004u16.to_be_bytes());
        assert_eq!(discovery_answer(&answer).unwrap(), ("203.0.113.9".to_owned(), 50004));
        assert!(discovery_answer(&answer[..20]).is_err());
    }
}
