//! The WebSocket messages the knob exchanges with its server: building the
//! opening request and packing/unpacking message frames. No hardware in
//! here, so it can be tested on a computer.

use alloc::format;
use alloc::string::String;

/// Kinds of frame we deal with.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    Text,
    Close,
    Ping,
    Pong,
    /// A piece of picture.
    Binary,
    /// Anything else (continuation frames); ignored.
    Other,
}

impl Kind {
    fn code(self) -> u8 {
        match self {
            Kind::Text => 1,
            Kind::Close => 8,
            Kind::Ping => 9,
            Kind::Pong => 10,
            Kind::Binary => 2,
            Kind::Other => 0,
        }
    }
}

/// The request that turns a web connection into a WebSocket. `nonce` is 16
/// random bytes.
pub fn opening_request(host: &str, path: &str, nonce: [u8; 16]) -> String {
    format!(
        "GET {path} HTTP/1.1\r\nHost: {host}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\
         Sec-WebSocket-Key: {}\r\nSec-WebSocket-Version: 13\r\n\r\n",
        base64(&nonce)
    )
}

/// Whether the server's reply to the opening request agrees to switch.
pub fn opening_accepted(reply_head: &str) -> bool {
    let status = reply_head.split("\r\n").next().unwrap_or("");
    status.split(' ').nth(1) == Some("101")
}

fn base64(bytes: &[u8]) -> String {
    const ALPHABET: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::new();
    for chunk in bytes.chunks(3) {
        let n = (chunk[0] as u32) << 16
            | (*chunk.get(1).unwrap_or(&0) as u32) << 8
            | *chunk.get(2).unwrap_or(&0) as u32;
        for i in 0..4 {
            if i <= chunk.len() {
                out.push(ALPHABET[(n >> (18 - 6 * i)) as usize & 63] as char);
            } else {
                out.push('=');
            }
        }
    }
    out
}

/// Longest message the knob sends: a piece of sound.
pub const MAX_SEND: usize = 1024;

/// Packs a message from the knob into `out` and returns the frame's length.
/// Messages from a client must be scrambled with a random `mask`.
pub fn pack(kind: Kind, payload: &[u8], mask: [u8; 4], out: &mut [u8]) -> Option<usize> {
    // Short messages say their length in one byte, longer ones in two more.
    let head = if payload.len() < 126 { 6 } else { 8 };
    if payload.len() > MAX_SEND || out.len() < head + payload.len() {
        return None;
    }
    out[0] = 0x80 | kind.code(); // a complete message of this kind
    if payload.len() < 126 {
        out[1] = 0x80 | payload.len() as u8; // scrambled, this long
    } else {
        out[1] = 0x80 | 126;
        out[2..4].copy_from_slice(&(payload.len() as u16).to_be_bytes());
    }
    out[head - 4..head].copy_from_slice(&mask);
    for (i, &byte) in payload.iter().enumerate() {
        out[head + i] = byte ^ mask[i % 4];
    }
    Some(head + payload.len())
}

/// One frame found at the start of the received bytes.
#[derive(Debug, PartialEq, Eq)]
pub struct Frame {
    pub kind: Kind,
    /// Where the message's content sits in the received bytes.
    pub payload: core::ops::Range<usize>,
    /// How many received bytes the frame takes up in all.
    pub len: usize,
}

/// What `unpack` found.
#[derive(Debug, PartialEq, Eq)]
pub enum Unpacked {
    Frame(Frame),
    /// Not all of the frame has arrived yet.
    Incomplete,
    /// The frame is longer than we are prepared to handle.
    TooLong,
}

/// Looks for a frame from the server at the start of `received`. Frames
/// longer than `max_payload` are refused.
pub fn unpack(received: &[u8], max_payload: usize) -> Unpacked {
    if received.len() < 2 {
        return Unpacked::Incomplete;
    }
    let complete = received[0] & 0x80 != 0;
    let kind = match (complete, received[0] & 0x0F) {
        (true, 1) => Kind::Text,
        (true, 2) => Kind::Binary,
        (_, 8) => Kind::Close,
        (_, 9) => Kind::Ping,
        (_, 10) => Kind::Pong,
        _ => Kind::Other,
    };
    let masked = received[1] & 0x80 != 0;
    let (payload_len, mut header) = match received[1] & 0x7F {
        126 => {
            if received.len() < 4 {
                return Unpacked::Incomplete;
            }
            (u16::from_be_bytes([received[2], received[3]]) as usize, 4)
        }
        127 => return Unpacked::TooLong,
        short => (short as usize, 2),
    };
    if masked {
        header += 4; // servers don't scramble, but skip the key if one does
    }
    if payload_len > max_payload {
        return Unpacked::TooLong;
    }
    if received.len() < header + payload_len {
        return Unpacked::Incomplete;
    }
    Unpacked::Frame(Frame {
        kind: if masked { Kind::Other } else { kind },
        payload: header..header + payload_len,
        len: header + payload_len,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn opening_request_is_well_formed() {
        let request = opening_request("porthole.example", "/device?key=abc", *b"0123456789abcdef");
        assert!(request.starts_with("GET /device?key=abc HTTP/1.1\r\nHost: porthole.example\r\n"));
        assert!(request.contains("Sec-WebSocket-Key: MDEyMzQ1Njc4OWFiY2RlZg==\r\n"));
        assert!(request.ends_with("\r\n\r\n"));
    }

    #[test]
    fn base64_pads() {
        assert_eq!(base64(b"M"), "TQ==");
        assert_eq!(base64(b"Ma"), "TWE=");
        assert_eq!(base64(b"Man"), "TWFu");
    }

    #[test]
    fn recognises_the_servers_agreement() {
        assert!(opening_accepted(
            "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"
        ));
        assert!(!opening_accepted("HTTP/1.1 403 Forbidden\r\n\r\n"));
        assert!(!opening_accepted(""));
    }

    #[test]
    fn packs_a_scrambled_frame() {
        let mut out = [0u8; 32];
        let n = pack(Kind::Text, b"hello", [1, 2, 3, 4], &mut out).unwrap();
        assert_eq!(n, 11);
        assert_eq!(&out[..6], &[0x81, 0x85, 1, 2, 3, 4]);
        let unscrambled: [u8; 5] = core::array::from_fn(|i| out[6 + i] ^ [1, 2, 3, 4][i % 4]);
        assert_eq!(&unscrambled, b"hello");
        // longer messages carry their length in two more bytes
        let mut long = [0u8; 400];
        let n = pack(Kind::Binary, &[7; 300], [0; 4], &mut long).unwrap();
        assert_eq!((n, long[1], long[2], long[3], long[8]), (308, 0x80 | 126, 1, 44, 7));
        assert_eq!(pack(Kind::Text, &[0; MAX_SEND + 1], [0; 4], &mut [0; 2000]), None);
        assert_eq!(pack(Kind::Text, &[0; 126], [0; 4], &mut [0; 130]), None);
    }

    #[test]
    fn unpacks_short_and_medium_frames() {
        let short = [0x81, 3, b'a', b'b', b'c', 0x89, 0];
        assert_eq!(
            unpack(&short, 100),
            Unpacked::Frame(Frame {
                kind: Kind::Text,
                payload: 2..5,
                len: 5
            })
        );
        assert_eq!(
            unpack(&short[5..], 100),
            Unpacked::Frame(Frame {
                kind: Kind::Ping,
                payload: 2..2,
                len: 2
            })
        );

        let mut medium = [0u8; 204];
        medium[..4].copy_from_slice(&[0x81, 126, 0, 200]);
        assert_eq!(
            unpack(&medium, 300),
            Unpacked::Frame(Frame {
                kind: Kind::Text,
                payload: 4..204,
                len: 204
            })
        );
        assert_eq!(unpack(&medium[..150], 300), Unpacked::Incomplete);
        assert_eq!(unpack(&medium, 100), Unpacked::TooLong);
        assert_eq!(unpack(&[0x81], 100), Unpacked::Incomplete);
        assert_eq!(unpack(&[0x82, 127, 0, 0], 100), Unpacked::TooLong);
        let binary = [0x82, 2, 7, 9];
        assert_eq!(
            unpack(&binary, 100),
            Unpacked::Frame(Frame { kind: Kind::Binary, payload: 2..4, len: 4 })
        );
    }
}
