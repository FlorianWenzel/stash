//! Draws every screen of the knob to a picture file, on a computer.
//! Run with tools/preview.sh.
extern crate alloc;

#[path = "../src/fonts.rs"]
mod fonts;
#[path = "../src/paint.rs"]
mod paint;
#[path = "../src/ui.rs"]
mod ui;

use paint::{H, W};
use ui::Screen;

fn main() {
    let out = std::env::args().nth(1).expect("usage: preview <folder>");
    // a made-up code, only to see the layout
    let side = 29;
    let dark: Vec<bool> = (0..side * side).map(|i| (i * 7 + i / side * 3) % 5 < 2).collect();
    let screens: Vec<(&str, Screen)> = vec![
        ("01-setup", Screen::Setup { side: side as i32, dark: &dark, hotspot: "Stash  ·  stashstash" }),
        ("02-connecting", Screen::Connecting { spin: 0.15, what: "joining Wi-Fi" }),
        ("03-select", Screen::Select { number: Some(12), name: "Electronics misc", count: 7, place: 11, places: 15, camera: true }),
        ("04-select-1", Screen::Select { number: Some(1), name: "", count: 0, place: 0, places: 4, camera: true }),
        ("05-select-long", Screen::Select { number: Some(128), name: "Schrauben & Muttern M3–M8", count: 1, place: 127, places: 129, camera: false }),
        ("06-new", Screen::Select { number: None, name: "", count: 0, place: 15, places: 16, camera: true }),
        ("06b-live", Screen::Live { number: Some(12), place: 11, places: 15 }),
        ("06c-live-new", Screen::Live { number: None, place: 15, places: 16 }),
        ("07-photo", Screen::Busy { number: 12, thinking: false, spin: 0.4 }),
        ("08-looking", Screen::Busy { number: 12, thinking: true, spin: 0.7 }),
        ("09-result", Screen::Result { number: 12, short: "USB-C Breakout", detail: "4x · 5V", choice: 0, choices: 3, left: 0.7, hold: 0.0 }),
        ("10-result-long", Screen::Result { number: 3, short: "Schrumpfschlauch Set", detail: "ca. 120 Stück, bunt", choice: 1, choices: 2, left: 0.2, hold: 0.0 }),
        ("11-result-hold", Screen::Result { number: 12, short: "USB-C Breakout", detail: "", choice: 0, choices: 1, left: 0.5, hold: 0.6 }),
        ("12-stored", Screen::Stored { number: 12, short: "USB-C Breakout" }),
        ("13-discarded", Screen::Discarded),
        ("14-failed", Screen::Failed { error: "no camera" }),
    ];
    // a stand-in for the camera's picture: stripes and a gradient
    let mut picture = vec![0u8; 140 * 140 * 2];
    for y in 0..140usize {
        for x in 0..140usize {
            let (r, g, b) = if (x / 20 + y / 20) % 2 == 0 { (x as u16 * 255 / 140, 120, y as u16 * 255 / 140) } else { (200, 190, 170) };
            let v = (r >> 3) << 11 | (g >> 2) << 5 | (b >> 3);
            picture[(y * 140 + x) * 2] = (v >> 8) as u8;
            picture[(y * 140 + x) * 2 + 1] = v as u8;
        }
    }
    for (name, screen) in &screens {
        let scene = ui::scene(screen);
        let mut bytes = vec![0u8; W * H * 2];
        // in strips of 40 rows, as on the knob
        for strip in 0..H / 40 {
            scene.render(strip * 40, 40, &mut bytes[strip * 40 * W * 2..], &picture);
        }
        let mut ppm = format!("P6 {W} {H} 255\n").into_bytes();
        for (i, px) in bytes.chunks_exact(2).enumerate() {
            let v = (px[0] as u16) << 8 | px[1] as u16;
            let (x, y) = ((i % W) as i32 - 180, (i / W) as i32 - 180);
            if x * x + y * y > 180 * 180 {
                ppm.extend([40, 40, 40]); // outside the round glass
            } else {
                ppm.extend([(v >> 8) as u8 & 0xF8, (v >> 3) as u8 & 0xFC, (v << 3) as u8]);
            }
        }
        std::fs::write(format!("{out}/{name}.ppm"), ppm).unwrap();
    }
}
