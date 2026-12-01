//! The messages between knob and server (see AGENTS.md): JSON, one object a
//! message.

use alloc::format;
use alloc::string::String;
use alloc::vec::Vec;

use serde::Deserialize;

#[derive(Deserialize, Debug, Clone)]
pub struct BoxInfo {
    pub id: u32,
    #[serde(default)]
    pub name: String,
    #[serde(default)]
    pub count: u32,
}

/// A shelf of boxes, numbered from the top left, row by row.
#[derive(Deserialize, Debug, Clone, Copy)]
pub struct Shelf {
    pub columns: usize,
    pub rows: usize,
}

/// One item found for a question.
#[derive(Deserialize, Debug, Clone)]
pub struct FoundItem {
    #[serde(default)]
    pub short_name: String,
    #[serde(default)]
    pub detail: String,
    #[serde(default, rename = "box")]
    pub number: u32,
}

#[derive(Deserialize, Debug, Clone, Default)]
pub struct Guess {
    #[serde(default)]
    pub short_name: String,
    #[serde(default)]
    pub detail: String,
}

#[derive(Deserialize, Debug, Clone)]
pub struct Capture {
    pub id: String,
    pub state: String,
    #[serde(default, rename = "box")]
    pub number: u32,
    #[serde(default)]
    pub short_name: String,
    #[serde(default)]
    pub detail: String,
    #[serde(default)]
    pub alternatives: Vec<Guess>,
    #[serde(default)]
    pub error: String,
}

#[derive(Deserialize, Debug)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum Incoming {
    Boxes {
        boxes: Vec<BoxInfo>,
        #[serde(default)]
        recent: Vec<u32>,
        /// The shelf the boxes stand on, if the server knows of one.
        #[serde(default)]
        shelf: Option<Shelf>,
    },
    Camera {
        online: bool,
    },
    Capture(Capture),
    /// The answer to a question asked by voice.
    Found {
        #[serde(default)]
        heard: String,
        #[serde(default)]
        items: Vec<FoundItem>,
        #[serde(default)]
        error: String,
    },
    Pong,
    #[serde(other)]
    Unknown,
}

pub fn parse(message: &[u8]) -> Option<Incoming> {
    serde_json::from_slice(message).ok()
}

/// "Take a photo for this box", or for a new one.
pub fn capture(number: Option<u32>) -> String {
    match number {
        Some(n) => format!(r#"{{"type":"capture","box":{n}}}"#),
        None => String::from(r#"{"type":"capture","box":"new"}"#),
    }
}

pub fn accept(id: &str, choice: usize) -> String {
    format!(r#"{{"type":"accept","id":"{id}","choice":{choice}}}"#)
}

pub fn discard(id: &str) -> String {
    format!(r#"{{"type":"discard","id":"{id}"}}"#)
}

/// "What follows is a question, spoken."
pub fn listen() -> String {
    String::from(r#"{"type":"listen"}"#)
}

/// "That was the question; what do you find?"
pub fn search() -> String {
    String::from(r#"{"type":"search"}"#)
}
