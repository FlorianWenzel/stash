//! What a phone needs from the display's own Wi-Fi hotspot before it can open
//! the setup page: an address (DHCP) and an answer to "where is this
//! website?" (DNS) that always points at the display, so the phone's "sign in
//! to network" sheet opens by itself.
//!
//! Only packet building lives here - no hardware, so it can be tested on a
//! computer.

/// The display's own address on its hotspot. Phones get .2 upwards.
pub const DEVICE_IP: [u8; 4] = [192, 168, 4, 1];
const NETMASK: [u8; 4] = [255, 255, 255, 0];
const LEASE_SECONDS: u32 = 3600;

const DHCP_OPTIONS_AT: usize = 240;
const DHCP_MAGIC: [u8; 4] = [0x63, 0x82, 0x53, 0x63];
const DHCP_DISCOVER: u8 = 1;
const DHCP_OFFER: u8 = 2;
const DHCP_REQUEST: u8 = 3;
const DHCP_ACK: u8 = 5;
/// Smallest reply some phones accept.
const DHCP_MIN_REPLY: usize = 300;

/// Which phone (by hardware address) has which address.
pub struct Leases {
    phones: [[u8; 6]; 8],
    used: usize,
    next: usize,
}

impl Default for Leases {
    fn default() -> Self {
        Self::new()
    }
}

impl Leases {
    pub const fn new() -> Self {
        Self {
            phones: [[0; 6]; 8],
            used: 0,
            next: 0,
        }
    }

    /// The address for a phone: the one it had before, else the next free
    /// one. When all are taken the oldest is handed out again.
    fn address_for(&mut self, phone: [u8; 6]) -> [u8; 4] {
        let slot = match self.phones[..self.used].iter().position(|p| *p == phone) {
            Some(slot) => slot,
            None => {
                let slot = if self.used < self.phones.len() {
                    self.used += 1;
                    self.used - 1
                } else {
                    self.next = (self.next + 1) % self.phones.len();
                    self.next
                };
                self.phones[slot] = phone;
                slot
            }
        };
        [DEVICE_IP[0], DEVICE_IP[1], DEVICE_IP[2], 2 + slot as u8]
    }
}

/// Finds one option in the options part of a DHCP packet.
fn dhcp_option(options: &[u8], wanted: u8) -> Option<&[u8]> {
    let mut at = 0;
    while at < options.len() {
        match options[at] {
            0 => at += 1,       // padding
            255 => return None, // end
            code => {
                let len = *options.get(at + 1)? as usize;
                let value = options.get(at + 2..at + 2 + len)?;
                if code == wanted {
                    return Some(value);
                }
                at += 2 + len;
            }
        }
    }
    None
}

/// Builds the answer to a phone's DHCP packet. Returns its length, or None
/// if the packet needs no answer. The answer is to be broadcast to port 68.
pub fn dhcp_reply(request: &[u8], leases: &mut Leases, out: &mut [u8]) -> Option<usize> {
    if request.len() < DHCP_OPTIONS_AT
        || out.len() < DHCP_MIN_REPLY
        || request[0] != 1 // not a request from a client
        || request[236..240] != DHCP_MAGIC
    {
        return None;
    }
    let options = &request[DHCP_OPTIONS_AT..];
    let reply_kind = match dhcp_option(options, 53)? {
        [DHCP_DISCOVER] => DHCP_OFFER,
        [DHCP_REQUEST] => DHCP_ACK,
        _ => return None,
    };
    // A request that names another DHCP server is not for us.
    if let Some(server) = dhcp_option(options, 54)
        && server != DEVICE_IP
    {
        return None;
    }
    let mut phone = [0u8; 6];
    phone.copy_from_slice(&request[28..34]);
    let address = leases.address_for(phone);

    out[..DHCP_MIN_REPLY].fill(0);
    out[0] = 2; // reply
    out[1] = request[1]; // hardware type
    out[2] = request[2]; // hardware address length
    out[4..8].copy_from_slice(&request[4..8]); // transaction id
    out[10..12].copy_from_slice(&request[10..12]); // flags
    out[16..20].copy_from_slice(&address); // "your address"
    out[20..24].copy_from_slice(&DEVICE_IP); // server
    out[28..44].copy_from_slice(&request[28..44]); // phone's hardware address
    out[236..240].copy_from_slice(&DHCP_MAGIC);

    let mut at = DHCP_OPTIONS_AT;
    let mut option = |code: u8, value: &[u8]| {
        out[at] = code;
        out[at + 1] = value.len() as u8;
        out[at + 2..at + 2 + value.len()].copy_from_slice(value);
        at += 2 + value.len();
    };
    option(53, &[reply_kind]);
    option(54, &DEVICE_IP); // server identifier
    option(51, &LEASE_SECONDS.to_be_bytes());
    option(1, &NETMASK);
    option(3, &DEVICE_IP); // router
    option(6, &DEVICE_IP); // DNS server
    out[at] = 255;
    Some(DHCP_MIN_REPLY)
}

/// Builds the answer to a DNS question: whatever name is asked for, the
/// address is the display's. Questions for anything but an IPv4 address get an
/// empty answer. Returns the answer's length.
pub fn dns_reply(query: &[u8], out: &mut [u8]) -> Option<usize> {
    const HEADER: usize = 12;
    if query.len() < HEADER || query[2] & 0x80 != 0 {
        return None; // too short, or itself an answer
    }
    if u16::from_be_bytes([query[4], query[5]]) != 1 {
        return None; // we only handle a single question
    }
    // The question: a name as length-prefixed labels ending in 0, then type
    // and class.
    let mut at = HEADER;
    loop {
        let len = *query.get(at)? as usize;
        if len & 0xC0 != 0 {
            return None; // compressed names don't occur in questions
        }
        at += 1 + len;
        if len == 0 {
            break;
        }
    }
    let question_end = at + 4;
    let kind = u16::from_be_bytes([*query.get(at)?, *query.get(at + 1)?]);
    let wants_ipv4 = kind == 1;

    let answer_len = if wants_ipv4 { 16 } else { 0 };
    if query.len() < question_end || out.len() < question_end + answer_len {
        return None;
    }
    out[..question_end].copy_from_slice(&query[..question_end]);
    out[2] = 0x80 | (query[2] & 0x01); // answer; keep "recursion desired"
    out[3] = 0x80; // recursion available, no error
    out[6..8].copy_from_slice(&(wants_ipv4 as u16).to_be_bytes()); // answers
    out[8..12].fill(0); // no authority or additional records
    if wants_ipv4 {
        let answer = &mut out[question_end..question_end + 16];
        answer[..2].copy_from_slice(&[0xC0, HEADER as u8]); // the name asked for
        answer[2..4].copy_from_slice(&1u16.to_be_bytes()); // IPv4 address
        answer[4..6].copy_from_slice(&1u16.to_be_bytes()); // internet
        answer[6..10].copy_from_slice(&30u32.to_be_bytes()); // valid for 30 s
        answer[10..12].copy_from_slice(&4u16.to_be_bytes());
        answer[12..16].copy_from_slice(&DEVICE_IP);
    }
    Some(question_end + answer_len)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn dhcp_packet(kind: u8, phone: [u8; 6], extra: &[u8]) -> [u8; 300] {
        let mut p = [0u8; 300];
        p[0] = 1;
        p[1] = 1;
        p[2] = 6;
        p[4..8].copy_from_slice(&[0xDE, 0xAD, 0xBE, 0xEF]);
        p[10] = 0x80;
        p[28..34].copy_from_slice(&phone);
        p[236..240].copy_from_slice(&DHCP_MAGIC);
        p[240..243].copy_from_slice(&[53, 1, kind]);
        p[243..243 + extra.len()].copy_from_slice(extra);
        p[243 + extra.len()] = 255;
        p
    }

    #[test]
    fn offers_then_acknowledges_the_same_address() {
        let mut leases = Leases::new();
        let mut out = [0u8; 400];
        let phone = [2, 0, 0, 0, 0, 7];
        let n = dhcp_reply(
            &dhcp_packet(DHCP_DISCOVER, phone, &[]),
            &mut leases,
            &mut out,
        )
        .unwrap();
        assert_eq!(n, 300);
        assert_eq!(out[0], 2);
        assert_eq!(&out[4..8], &[0xDE, 0xAD, 0xBE, 0xEF]);
        assert_eq!(&out[16..20], &[192, 168, 4, 2]);
        assert_eq!(&out[28..34], &phone);
        let options = &out[240..n];
        assert_eq!(dhcp_option(options, 53), Some(&[DHCP_OFFER][..]));
        assert_eq!(dhcp_option(options, 6), Some(&DEVICE_IP[..]));
        assert_eq!(dhcp_option(options, 1), Some(&NETMASK[..]));

        let request = dhcp_packet(DHCP_REQUEST, phone, &[54, 4, 192, 168, 4, 1]);
        dhcp_reply(&request, &mut leases, &mut out).unwrap();
        assert_eq!(dhcp_option(&out[240..], 53), Some(&[DHCP_ACK][..]));
        assert_eq!(&out[16..20], &[192, 168, 4, 2]);
    }

    #[test]
    fn different_phones_get_different_addresses() {
        let mut leases = Leases::new();
        let mut out = [0u8; 400];
        for i in 0..10u8 {
            let packet = dhcp_packet(DHCP_DISCOVER, [2, 0, 0, 0, 0, i], &[]);
            dhcp_reply(&packet, &mut leases, &mut out).unwrap();
            assert!((2..10).contains(&out[19]));
            if i < 8 {
                assert_eq!(out[19], 2 + i);
            }
        }
    }

    #[test]
    fn ignores_requests_meant_for_another_server() {
        let mut leases = Leases::new();
        let mut out = [0u8; 400];
        let request = dhcp_packet(DHCP_REQUEST, [2, 0, 0, 0, 0, 1], &[54, 4, 10, 0, 0, 1]);
        assert_eq!(dhcp_reply(&request, &mut leases, &mut out), None);
        assert_eq!(dhcp_reply(&[0u8; 20], &mut leases, &mut out), None);
    }

    fn dns_query(kind: u16) -> ([u8; 64], usize) {
        let mut q = [0u8; 64];
        q[..2].copy_from_slice(&[0x12, 0x34]);
        q[2] = 0x01;
        q[5] = 1;
        let name = b"\x07example\x03com\x00";
        q[12..12 + name.len()].copy_from_slice(name);
        let at = 12 + name.len();
        q[at..at + 2].copy_from_slice(&kind.to_be_bytes());
        q[at + 2..at + 4].copy_from_slice(&1u16.to_be_bytes());
        (q, at + 4)
    }

    #[test]
    fn every_name_resolves_to_the_display() {
        let (q, len) = dns_query(1);
        let mut out = [0u8; 128];
        let n = dns_reply(&q[..len], &mut out).unwrap();
        assert_eq!(n, len + 16);
        assert_eq!(&out[..2], &[0x12, 0x34]);
        assert_eq!(out[2], 0x81);
        assert_eq!(&out[6..8], &[0, 1]);
        assert_eq!(&out[n - 4..n], &DEVICE_IP);
    }

    #[test]
    fn other_record_types_get_an_empty_answer() {
        let (q, len) = dns_query(28); // IPv6 address
        let mut out = [0u8; 128];
        let n = dns_reply(&q[..len], &mut out).unwrap();
        assert_eq!(n, len);
        assert_eq!(&out[6..8], &[0, 0]);
        assert_eq!(dns_reply(&q[..5], &mut out), None);
    }
}
