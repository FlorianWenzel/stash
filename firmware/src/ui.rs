//! What the knob shows: each screen as a list of shapes. Hardware-free, so
//! the screens can be drawn to picture files on a computer
//! (`tools/preview.sh`).

use alloc::format;
use alloc::string::String;

use crate::fonts::{Font, HUGE, LARGE, MID, SMALL, TEXT};
use crate::paint::{Rgb, Scene, text_width};

const WHITE: Rgb = (255, 255, 255);
const GREY: Rgb = (150, 156, 168);
const DIM: Rgb = (86, 90, 100);
const TRACK: Rgb = (38, 40, 46);
const ACCENT: Rgb = (255, 96, 48);
const GOOD: Rgb = (70, 220, 130);
const BAD: Rgb = (255, 80, 80);

const RIM_IN: f32 = 167.0;
const RIM_OUT: f32 = 175.0;

pub enum Screen<'a> {
    /// No Wi-Fi yet: the code for joining the knob's own hotspot.
    Setup { side: i32, dark: &'a [bool], hotspot: &'a str },
    /// Joining the Wi-Fi or reaching the server. `spin` is in turns.
    Connecting { spin: f32, what: &'a str },
    /// Choosing a box. `number` is `None` for "a new box".
    Select { number: Option<u32>, name: &'a str, count: u32, place: usize, places: usize, camera: bool },
    /// Choosing a box on the shelf: a small picture of the shelf with the
    /// chosen box lit. `counts` has the number of items in each place, row
    /// by row from the top left; `chosen` is an index into it.
    Shelf { columns: usize, rows: usize, counts: &'a [u32], chosen: usize, camera: bool },
    /// Waiting for photo or recognition.
    Busy { number: u32, thinking: bool, spin: f32 },
    /// What was recognised. `left` runs from 1 to 0 until it is kept by
    /// itself; `hold` from 0 to 1 while a finger rests on the screen.
    Result { number: u32, short: &'a str, detail: &'a str, choice: usize, choices: usize, left: f32, hold: f32 },
    Stored { number: u32, short: &'a str },
    /// A finger rests on the glass and a question is being spoken.
    Listening { spin: f32 },
    /// The question is with the server.
    Searching { spin: f32 },
    /// Something found for the question: item `index` of `total`, in box
    /// `number`. With a shelf (`columns` not 0) the box is shown on it.
    Found { short: &'a str, detail: &'a str, number: u32, index: usize, total: usize, columns: usize, rows: usize, counts: &'a [u32] },
    /// Nothing found; `heard` is what was understood, if anything.
    NotFound { heard: &'a str, why: &'a str },
    Discarded,
    Failed { error: &'a str },
}

/// A small picture of the shelf, centred on row `cy` and at most `size`
/// pixels wide and high, with the box at `chosen` lit and those that hold
/// something brighter than the empty ones.
fn shelf_map(s: &mut Scene, columns: usize, rows: usize, counts: &[u32], chosen: usize, cy: i32, size: i32) {
    let most = columns.max(rows).max(1) as i32;
    let pitch = (size / most).min(46);
    let gap = (pitch / 9).max(2);
    let (wide, high) = (columns as i32 * pitch - gap, rows as i32 * pitch - gap);
    let (left, top) = (180 - wide / 2, cy - high / 2);
    for place in 0..columns * rows {
        let (x, y) = (left + (place % columns) as i32 * pitch, top + (place / columns) as i32 * pitch);
        let filled = counts.get(place).copied().unwrap_or(0) > 0;
        let (tile, ink) = if place == chosen {
            (ACCENT, WHITE)
        } else if filled {
            ((66, 70, 80), (190, 195, 205))
        } else {
            ((30, 32, 37), DIM)
        };
        s.tile(x, y, pitch - gap, pitch - gap, (pitch / 6).max(2), tile);
        if pitch >= 34 {
            let font = &SMALL;
            s.text(font, &format!("{}", place + 1), x + (pitch - gap) / 2, y + (pitch - gap + font.cap as i32) / 2, ink);
        }
    }
}

/// The widest text that fits at a height `dy` below or above the centre.
fn room(dy: i32) -> i32 {
    let r = 158i32;
    let inside = (r * r - dy * dy).max(0) as f32;
    // twice the half-chord; a rough square root is plenty
    let mut half = r as f32;
    for _ in 0..6 {
        half = 0.5 * (half + inside / half.max(1.0));
    }
    (half * 2.0) as i32
}

/// Draws a line in the largest of the given fonts in which it fits, cut
/// short with "…" if it fits in none.
fn fitted(scene: &mut Scene, fonts: &[&'static Font], text: &str, baseline: i32, color: Rgb) {
    let mut shown = String::from(text);
    for (i, font) in fonts.iter().enumerate() {
        // the line is narrowest at whichever of its top and bottom is further from the centre
        let cap = font.cap as i32;
        let wide = room((baseline - 180).abs().max((baseline - cap - 180).abs()));
        if text_width(font, &shown) <= wide {
            scene.text(font, &shown, 180, baseline, color);
            return;
        }
        if i + 1 == fonts.len() {
            while shown.chars().count() > 1 {
                shown.pop();
                let cut = format!("{shown}…");
                if text_width(font, &cut) <= wide {
                    scene.text(font, &cut, 180, baseline, color);
                    return;
                }
            }
        }
    }
}

pub fn scene(screen: &Screen<'_>) -> Scene {
    let mut s = Scene::new();
    match *screen {
        Screen::Setup { side, dark, hotspot } => {
            let scale = (190 / side.max(1)).max(1);
            let corner = 180 - side * scale / 2;
            s.shapes.push(crate::paint::Shape::Squares {
                x: corner,
                y: corner - 8,
                side,
                scale,
                dark: dark.into(),
            });
            s.text(&SMALL, "Join Wi-Fi", 180, 52, GREY);
            s.text(&TEXT, hotspot, 180, 318, WHITE);
        }
        Screen::Connecting { spin, what } => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            s.arc(RIM_IN, RIM_OUT, spin, 0.08, ACCENT);
            s.text(&LARGE, "stash", 180, 176, WHITE);
            s.text(&SMALL, what, 180, 216, GREY);
        }
        Screen::Select { number, name, count, place, places, camera } => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            // where this box is among all of them, like the hand of a clock
            let places = places.max(1) as f32;
            let half = (0.5 / places).clamp(0.015, 0.25);
            s.arc(RIM_IN, RIM_OUT, place as f32 / places, half, ACCENT);
            s.text(&SMALL, "BOX", 180, 84, DIM);
            match number {
                Some(n) => s.text(&HUGE, &format!("{n}"), 180, 232, WHITE),
                None => s.text(&HUGE, "+", 180, 222, ACCENT),
            }
            if number.is_none() {
                fitted(&mut s, &[&TEXT], "new box", 272, GREY);
            } else if !name.is_empty() {
                fitted(&mut s, &[&TEXT, &SMALL], name, 272, GREY);
            }
            if !camera {
                s.text(&SMALL, "no camera", 180, 304, BAD);
            } else if number.is_some() {
                let items = match count {
                    0 => String::from("empty"),
                    1 => String::from("1 item"),
                    n => format!("{n} items"),
                };
                s.text(&SMALL, &items, 180, 304, DIM);
            }
        }
        Screen::Shelf { columns, rows, counts, chosen, camera } => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            let places = (columns * rows).max(1);
            let half = (0.5 / places as f32).clamp(0.015, 0.25);
            s.arc(RIM_IN, RIM_OUT, chosen as f32 / places as f32, half, ACCENT);
            shelf_map(&mut s, columns, rows, counts, chosen, 146, 190);
            s.text(&MID, &format!("{}", chosen + 1), 180, 296, WHITE);
            if !camera {
                s.text(&SMALL, "no camera", 180, 323, BAD);
            } else {
                let items = match counts.get(chosen).copied().unwrap_or(0) {
                    0 => String::from("empty"),
                    1 => String::from("1 item"),
                    n => format!("{n} items"),
                };
                s.text(&SMALL, &items, 180, 323, DIM);
            }
        }
        Screen::Busy { number, thinking, spin } => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            s.arc(RIM_IN, RIM_OUT, spin, 0.1, ACCENT);
            s.text(&LARGE, if thinking { "Looking" } else { "Photo" }, 180, 186, WHITE);
            s.text(&SMALL, &format!("box {number}"), 180, 226, GREY);
        }
        Screen::Result { number, short, detail, choice, choices, left, hold } => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            if hold > 0.0 {
                // filling up towards "throw it away"
                let part = hold.clamp(0.0, 1.0);
                s.arc(RIM_IN, RIM_OUT, part / 2.0, part / 2.0, BAD);
            } else {
                // running down towards "keep it"
                let part = left.clamp(0.0, 1.0);
                s.arc(RIM_IN, RIM_OUT, part / 2.0, part / 2.0, GOOD);
            }
            fitted(&mut s, &[&LARGE, &TEXT, &SMALL], short, 166, WHITE);
            if !detail.is_empty() {
                fitted(&mut s, &[&TEXT, &SMALL], detail, 206, GREY);
            }
            s.text(&TEXT, &format!("Box {number}"), 180, 262, ACCENT);
            if choices > 1 {
                // one dot per guess, the shown one lit
                let gap = 18.0;
                let first = 180.0 - gap * (choices as f32 - 1.0) / 2.0;
                for i in 0..choices {
                    let color = if i == choice { WHITE } else { DIM };
                    s.disc(first + gap * i as f32, 286.0, 4.0, color);
                }
            }
            let hint = if hold > 0.0 { "hold to discard" } else { "tap to keep" };
            s.text(&SMALL, hint, 180, 318, DIM);
        }
        Screen::Stored { number, short } => {
            s.ring(RIM_IN, RIM_OUT, GOOD);
            s.text(&LARGE, "Stored", 180, 166, GOOD);
            fitted(&mut s, &[&TEXT, &SMALL], short, 206, WHITE);
            s.text(&TEXT, &format!("Box {number}"), 180, 262, GREY);
        }
        Screen::Listening { spin } => {
            // the ring breathes while the knob listens
            let (breath, _) = crate::paint::sin_cos(spin);
            s.ring(RIM_IN - 3.0 - 3.0 * breath, RIM_OUT, ACCENT);
            s.text(&LARGE, "Listening", 180, 180, WHITE);
            s.text(&SMALL, "let go to search", 180, 220, GREY);
        }
        Screen::Searching { spin } => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            s.arc(RIM_IN, RIM_OUT, spin, 0.1, ACCENT);
            s.text(&LARGE, "Searching", 180, 192, WHITE);
        }
        Screen::Found { short, detail, number, index, total, columns, rows, counts } => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            fitted(&mut s, &[&LARGE, &TEXT, &SMALL], short, 88, WHITE);
            if !detail.is_empty() {
                fitted(&mut s, &[&SMALL], detail, 114, GREY);
            }
            if columns > 0 && rows > 0 {
                shelf_map(&mut s, columns, rows, counts, (number as usize).saturating_sub(1), 196, 140);
                s.text(&LARGE, &format!("Box {number}"), 180, 300, ACCENT);
            } else {
                s.text(&SMALL, "BOX", 180, 170, DIM);
                s.text(&MID, &format!("{number}"), 180, 240, ACCENT);
            }
            if total > 1 {
                let gap = 16.0;
                let first = 180.0 - gap * (total as f32 - 1.0) / 2.0;
                for i in 0..total {
                    s.disc(first + gap * i as f32, 321.0, 3.5, if i == index { WHITE } else { DIM });
                }
            }
        }
        Screen::NotFound { heard, why } => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            fitted(&mut s, &[&LARGE, &TEXT], why, 170, GREY);
            if !heard.is_empty() {
                fitted(&mut s, &[&TEXT, &SMALL], heard, 212, DIM);
            }
            s.text(&SMALL, "tap to go back", 180, 252, DIM);
        }
        Screen::Discarded => {
            s.ring(RIM_IN, RIM_OUT, TRACK);
            s.text(&LARGE, "Discarded", 180, 190, GREY);
        }
        Screen::Failed { error } => {
            s.ring(RIM_IN, RIM_OUT, BAD);
            fitted(&mut s, &[&LARGE, &TEXT], error, 186, BAD);
            s.text(&SMALL, "tap to go back", 180, 226, DIM);
        }
    }
    s
}
