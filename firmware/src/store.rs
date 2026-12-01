//! What the knob remembers while switched off: the Wi-Fi it belongs to.
//! Kept as one small record in flash memory; this file only packs and unpacks
//! that record, so it can be tested on a computer.

use alloc::string::String;

/// The Wi-Fi network the knob joins.
#[derive(Clone, Debug, PartialEq, Eq, Default)]
pub struct Wifi {
    pub name: String,
    pub password: String,
}

pub const MAX_WIFI_NAME: usize = 32;
pub const MAX_WIFI_PASSWORD: usize = 64;

/// Size of the record in flash.
pub const RECORD_LEN: usize = 128;
const MARKER: &[u8; 4] = b"STS1";
const NAME_AT: usize = 5;
const PASSWORD_AT: usize = NAME_AT + MAX_WIFI_NAME + 1;
const CHECK_AT: usize = RECORD_LEN - 1;

fn check_byte(record: &[u8; RECORD_LEN]) -> u8 {
    record[..CHECK_AT].iter().fold(0x5A, |sum, &b| sum.wrapping_mul(31).wrapping_add(b))
}

/// Packs the record. Fails if the Wi-Fi name or password is too long.
pub fn pack(wifi: &Wifi) -> Option<[u8; RECORD_LEN]> {
    let (name, password) = (wifi.name.as_bytes(), wifi.password.as_bytes());
    if name.is_empty() || name.len() > MAX_WIFI_NAME || password.len() > MAX_WIFI_PASSWORD {
        return None;
    }
    let mut record = [0u8; RECORD_LEN];
    record[..4].copy_from_slice(MARKER);
    record[4] = name.len() as u8;
    record[NAME_AT..NAME_AT + name.len()].copy_from_slice(name);
    record[PASSWORD_AT - 1] = password.len() as u8;
    record[PASSWORD_AT..PASSWORD_AT + password.len()].copy_from_slice(password);
    record[CHECK_AT] = check_byte(&record);
    Some(record)
}

/// Unpacks the record. None if the flash holds no valid record (first start,
/// or damaged); then the knob starts in setup mode.
pub fn unpack(record: &[u8; RECORD_LEN]) -> Option<Wifi> {
    if &record[..4] != MARKER || record[CHECK_AT] != check_byte(record) {
        return None;
    }
    let name_len = record[4] as usize;
    let password_len = record[PASSWORD_AT - 1] as usize;
    if name_len == 0 || name_len > MAX_WIFI_NAME || password_len > MAX_WIFI_PASSWORD {
        return None;
    }
    let text = |bytes: &[u8]| core::str::from_utf8(bytes).ok().map(String::from);
    Some(Wifi {
        name: text(&record[NAME_AT..NAME_AT + name_len])?,
        password: text(&record[PASSWORD_AT..PASSWORD_AT + password_len])?,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn survives_a_round_trip() {
        let wifi = Wifi { name: "FRITZ!Box 7590 ÄÖ".into(), password: "geheim 123".into() };
        assert_eq!(unpack(&pack(&wifi).unwrap()), Some(wifi));
        let open = Wifi { name: "cafe".into(), password: String::new() };
        assert_eq!(unpack(&pack(&open).unwrap()), Some(open));
    }

    #[test]
    fn longest_name_and_password_fit() {
        let wifi = Wifi { name: "n".repeat(32), password: "p".repeat(64) };
        assert_eq!(unpack(&pack(&wifi).unwrap()), Some(wifi));
        assert_eq!(pack(&Wifi { name: "n".repeat(33), password: String::new() }), None);
        assert_eq!(pack(&Wifi::default()), None);
    }

    #[test]
    fn rejects_empty_or_damaged_flash() {
        assert_eq!(unpack(&[0xFF; RECORD_LEN]), None);
        let mut record = pack(&Wifi { name: "home".into(), password: "12345678".into() }).unwrap();
        record[NAME_AT] ^= 1;
        assert_eq!(unpack(&record), None);
    }
}
