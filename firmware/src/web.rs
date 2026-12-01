//! Reading web requests and form fields. No hardware in here, so it can be
//! tested on a computer.

use alloc::string::String;
use alloc::vec::Vec;

/// The first line and headers of a web request.
#[derive(Debug, PartialEq, Eq)]
pub struct Request<'a> {
    pub method: &'a str,
    /// Path without the query, e.g. "/api/state".
    pub path: &'a str,
    /// Whatever follows the "?" in the address ("" if nothing).
    pub query: &'a str,
    /// Length of the body that follows the headers.
    pub body_len: usize,
}

/// Where the headers end (index just past the blank line), once they have
/// arrived completely.
pub fn head_end(received: &[u8]) -> Option<usize> {
    received
        .windows(4)
        .position(|w| w == b"\r\n\r\n")
        .map(|at| at + 4)
}

/// Parses the request line and the headers we care about.
pub fn parse_head(head: &str) -> Option<Request<'_>> {
    let mut lines = head.split("\r\n");
    let mut first = lines.next()?.split(' ');
    let method = first.next()?;
    let target = first.next()?;
    let (path, query) = target.split_once('?').unwrap_or((target, ""));
    let mut body_len = 0;
    for line in lines {
        if let Some((name, value)) = line.split_once(':')
            && name.eq_ignore_ascii_case("content-length")
        {
            body_len = value.trim().parse().ok()?;
        }
    }
    Some(Request {
        method,
        path,
        query,
        body_len,
    })
}

/// The value of one field of a submitted form ("a=1&b=two+words"), decoded.
pub fn form_value(form: &str, wanted: &str) -> Option<String> {
    form.split('&').find_map(|pair| {
        let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
        (name == wanted).then(|| url_decode(value))?
    })
}

/// Undoes the encoding browsers apply to form fields: "+" is a space and
/// "%41" is the byte 0x41.
fn url_decode(text: &str) -> Option<String> {
    let bytes = text.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut at = 0;
    while at < bytes.len() {
        match bytes[at] {
            b'+' => out.push(b' '),
            b'%' => {
                let hex = text.get(at + 1..at + 3)?;
                out.push(u8::from_str_radix(hex, 16).ok()?);
                at += 2;
            }
            other => out.push(other),
        }
        at += 1;
    }
    String::from_utf8(out).ok()
}

/// Appends text to a JSON document as a quoted string.
pub fn push_json_string(json: &mut String, text: &str) {
    json.push('"');
    for c in text.chars() {
        match c {
            '"' => json.push_str("\\\""),
            '\\' => json.push_str("\\\\"),
            c if (c as u32) < 0x20 => {
                json.push_str("\\u00");
                for shift in [4, 0] {
                    json.push(char::from_digit((c as u32 >> shift) & 0xF, 16).unwrap());
                }
            }
            c => json.push(c),
        }
    }
    json.push('"');
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn finds_the_end_of_the_headers() {
        assert_eq!(head_end(b"GET / HTTP/1.1\r\nHost: x\r\n\r\nbody"), Some(27));
        assert_eq!(head_end(b"GET / HTTP/1.1\r\nHost: x\r\n"), None);
    }

    #[test]
    fn parses_a_request() {
        let head = "POST /api/set?goals=3 HTTP/1.1\r\nHost: porthole\r\ncontent-LENGTH: 12\r\n\r\n";
        assert_eq!(
            parse_head(head),
            Some(Request {
                method: "POST",
                path: "/api/set",
                query: "goals=3",
                body_len: 12
            })
        );
        let plain = parse_head("GET / HTTP/1.1\r\n\r\n").unwrap();
        assert_eq!((plain.path, plain.query, plain.body_len), ("/", "", 0));
        assert_eq!(parse_head("nonsense"), None);
    }

    #[test]
    fn decodes_form_fields() {
        let form = "ssid=Fritz%21Box+7590&pass=a%26b%3Dc&empty=&umlaut=M%C3%BCnchen";
        assert_eq!(form_value(form, "ssid").as_deref(), Some("Fritz!Box 7590"));
        assert_eq!(form_value(form, "pass").as_deref(), Some("a&b=c"));
        assert_eq!(form_value(form, "empty").as_deref(), Some(""));
        assert_eq!(form_value(form, "umlaut").as_deref(), Some("München"));
        assert_eq!(form_value(form, "missing"), None);
        assert_eq!(form_value("bad=%zz", "bad"), None);
        assert_eq!(form_value("bad=%4", "bad"), None);
    }

    #[test]
    fn escapes_json_strings() {
        let mut json = String::new();
        push_json_string(&mut json, "Wi-Fi \"Müller\"\\\n");
        assert_eq!(json, "\"Wi-Fi \\\"Müller\\\"\\\\\\u000a\"");
    }
}
