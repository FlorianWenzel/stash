//! Painting. A picture is a list of shapes (letters, arcs, discs); it is drawn
//! a strip at a time straight into the bytes that go to the display, so no
//! copy of the whole screen is kept in memory.
//!
//! Hardware-free, and whole numbers only where it is done per pixel: on the
//! chip those loops are several times faster than the same with fractions.

use alloc::vec::Vec;

use crate::fonts::{DATA, Font, Glyph};

pub const W: usize = 360;
pub const H: usize = 360;
const CENTRE: i32 = 180;

pub type Rgb = (u8, u8, u8);

/// Where an arc ends, either side of its middle.
#[derive(Clone, Copy)]
pub enum End {
    /// Up to a quarter turn either side: the sine of that angle in 4096ths.
    /// The end is then a fixed distance sideways from the arc's middle line.
    Near(i32),
    /// More than that: the cosine in 4096ths, and 256 / the sine.
    Far(i32, i32),
}

pub enum Shape {
    /// One letter; `x`, `y` is the top left of its picture.
    Letter { x: i32, y: i32, w: i32, h: i32, at: usize, color: Rgb },
    /// Part of a ring around the centre of the screen.
    Arc {
        /// Radii in sixteenths of a pixel.
        r_in: i32,
        r_out: i32,
        /// Direction of the arc's middle, in 4096ths.
        dir: (i32, i32),
        /// Where the arc ends; `None` for a full ring.
        edge: Option<End>,
        color: Rgb,
    },
    /// A filled circle; centre and radius in sixteenths of a pixel.
    Disc { x: i32, y: i32, r: i32, color: Rgb },
    /// The camera's picture, shown as a disc: `side` pixels a side, each
    /// drawn `scale` times as large, centred on the screen.
    Picture { radius: i32, side: i32, scale: i32 },
    /// A grid of black squares on a white field (a QR code).
    Squares { x: i32, y: i32, side: i32, scale: i32, dark: Vec<bool> },
}

#[derive(Default)]
pub struct Scene {
    pub shapes: Vec<Shape>,
}

fn glyph(font: &'static Font, ch: char) -> &'static Glyph {
    let found = |c: char| font.glyphs.iter().find(|g| g.ch == c);
    found(ch).or_else(|| found('?')).unwrap_or(&font.glyphs[0])
}

/// Width of a line of text in pixels.
pub fn text_width(font: &'static Font, text: &str) -> i32 {
    text.chars().map(|ch| glyph(font, ch).advance as i32).sum()
}

impl Scene {
    pub fn new() -> Self {
        Self::default()
    }

    /// A line of text centred on `cx`, standing on `baseline`.
    pub fn text(&mut self, font: &'static Font, text: &str, cx: i32, baseline: i32, color: Rgb) {
        let mut pen = cx - text_width(font, text) / 2;
        for ch in text.chars() {
            let g = glyph(font, ch);
            if g.w > 0 && g.h > 0 {
                self.shapes.push(Shape::Letter {
                    x: pen + g.left as i32,
                    y: baseline - g.top as i32,
                    w: g.w as i32,
                    h: g.h as i32,
                    at: g.at as usize,
                    color,
                });
            }
            pen += g.advance as i32;
        }
    }

    /// Part of a ring between two radii. `middle` and `half` are in turns
    /// (1.0 is once round): the arc reaches `half` either side of `middle`,
    /// where 0 is the top of the screen and a quarter is the right.
    pub fn arc(&mut self, r_in: f32, r_out: f32, middle: f32, half: f32, color: Rgb) {
        let (sin, cos) = sin_cos(middle);
        let edge = if half >= 0.5 {
            None
        } else {
            let (sin, cos) = sin_cos(half.max(0.0));
            Some(if half <= 0.25 {
                End::Near((sin * 4096.0) as i32)
            } else {
                End::Far((cos * 4096.0) as i32, (256.0 / sin.max(0.0625)) as i32)
            })
        };
        self.shapes.push(Shape::Arc {
            r_in: (r_in * 16.0) as i32,
            r_out: (r_out * 16.0) as i32,
            dir: ((sin * 4096.0) as i32, (-cos * 4096.0) as i32),
            edge,
            color,
        });
    }

    pub fn ring(&mut self, r_in: f32, r_out: f32, color: Rgb) {
        self.arc(r_in, r_out, 0.0, 1.0, color);
    }

    pub fn disc(&mut self, x: f32, y: f32, r: f32, color: Rgb) {
        self.shapes.push(Shape::Disc {
            x: (x * 16.0) as i32,
            y: (y * 16.0) as i32,
            r: (r * 16.0) as i32,
            color,
        });
    }

    /// The camera's picture as a disc in the middle of the screen.
    pub fn picture(&mut self, radius: i32, side: i32, scale: i32) {
        self.shapes.push(Shape::Picture { radius, side, scale });
    }

    /// Draws rows `y0 .. y0 + rows` into `buf`: two bytes a pixel, RGB565,
    /// high byte first. `picture` is the camera's picture in the same form,
    /// for a `Picture` shape (empty if there is none).
    pub fn render(&self, y0: usize, rows: usize, buf: &mut [u8], picture: &[u8]) {
        buf[..rows * W * 2].fill(0);
        for shape in &self.shapes {
            for row in 0..rows {
                let y = (y0 + row) as i32;
                let line = &mut buf[row * W * 2..(row + 1) * W * 2];
                match shape {
                    Shape::Letter { x, y: top, w, h, at, color } => {
                        if y < *top || y >= top + h {
                            continue;
                        }
                        let picture = &DATA[at + ((y - top) * w) as usize..][..*w as usize];
                        for (i, &opacity) in picture.iter().enumerate() {
                            let px = x + i as i32;
                            if opacity > 0 && (0..W as i32).contains(&px) {
                                blend(line, px as usize, *color, opacity as u32 + (opacity as u32 >> 7));
                            }
                        }
                    }
                    Shape::Arc { r_in, r_out, dir, edge, color } => {
                        arc_row(line, y - CENTRE, *r_in, *r_out, *dir, *edge, *color);
                    }
                    Shape::Disc { x, y: cy, r, color } => {
                        let dy = y * 16 - cy;
                        if dy.abs() > r + 16 || *r < 8 {
                            continue;
                        }
                        let from = ((x - r) / 16 - 1).max(0);
                        let to = ((x + r) / 16 + 1).min(W as i32 - 1);
                        for px in from..=to {
                            let dx = px * 16 - x;
                            // distance by one refining step from the radius: exact at the edge
                            let dist = ((dx * dx + dy * dy) / r + r) / 2;
                            let cover = ((r - dist) * 16 + 128).clamp(0, 256);
                            if cover > 0 {
                                blend(line, px as usize, *color, cover as u32);
                            }
                        }
                    }
                    Shape::Picture { radius, side, scale } => {
                        let dy = y - CENTRE;
                        if dy.abs() >= *radius || picture.len() < (side * side * 2) as usize {
                            continue;
                        }
                        let half = isqrt((radius * radius - dy * dy) as u32) as i32;
                        let corner = CENTRE - side * scale / 2;
                        let sy = (y - corner) / scale;
                        if !(0..*side).contains(&sy) {
                            continue;
                        }
                        let from = (CENTRE - half).max(corner).max(0);
                        let to = (CENTRE + half).min(corner + side * scale - 1).min(W as i32 - 1);
                        let source = &picture[(sy * side * 2) as usize..][..(*side * 2) as usize];
                        for px in from..=to {
                            let sx = ((px - corner) / scale) as usize;
                            line[px as usize * 2] = source[sx * 2];
                            line[px as usize * 2 + 1] = source[sx * 2 + 1];
                        }
                    }
                    Shape::Squares { x, y: top, side, scale, dark } => {
                        let quiet = scale * 2;
                        if y < top - quiet || y >= top + side * scale + quiet {
                            continue;
                        }
                        let gy = (y - top).div_euclid(*scale);
                        for px in (x - quiet).max(0)..(x + side * scale + quiet).min(W as i32) {
                            let gx = (px - x).div_euclid(*scale);
                            let inside = (0..*side).contains(&gx) && (0..*side).contains(&gy);
                            let is_dark = inside && dark[(gy * side + gx) as usize];
                            let v: u8 = if is_dark { 0x00 } else { 0xFF };
                            line[px as usize * 2] = v;
                            line[px as usize * 2 + 1] = v;
                        }
                    }
                }
            }
        }
    }
}

fn arc_row(
    line: &mut [u8],
    dy: i32,
    r_in: i32,
    r_out: i32,
    dir: (i32, i32),
    edge: Option<End>,
    color: Rgb,
) {
    let outer = r_out / 16 + 1;
    if dy.abs() > outer {
        return;
    }
    let reach = isqrt((outer * outer - dy * dy) as u32) as i32 + 1;
    let inner = r_in / 16 - 1;
    let hole = if dy.abs() < inner {
        isqrt((inner * inner - dy * dy) as u32) as i32 - 1
    } else {
        -1
    };
    let spans = if hole < 0 {
        [(CENTRE - reach, CENTRE + reach), (1, 0)]
    } else {
        [(CENTRE - reach, CENTRE - hole), (CENTRE + hole, CENTRE + reach)]
    };
    // 65536 / radius at the middle of the band; close enough across it
    let r_mid = (r_in + r_out) / 2;
    let inv_mid = (65536 * 16) / r_mid.max(1);
    for (from, to) in spans {
        for px in from.max(0)..=to.min(W as i32 - 1) {
            let dx = px - CENTRE;
            let r2 = dx * dx + dy * dy;
            // radius in sixteenths: one refining step from the middle radius
            let r = (r_mid + ((r2 * inv_mid) >> 12)) / 2;
            let radial = ((r - r_in).min(r_out - r) * 16 + 128).clamp(0, 256);
            if radial <= 0 {
                continue;
            }
            // how far inside the arc's end this pixel is, in 256ths of a pixel
            let inside = match edge {
                None => 128,
                Some(End::Near(sine)) => {
                    let along = dx * dir.0 + dy * dir.1;
                    let sideways = (dx * dir.1 - dy * dir.0).abs();
                    if along < 0 { -128 } else { ((r * sine) >> 8) - (sideways >> 4) }
                }
                Some(End::Far(cosine_at_end, sharpen)) => {
                    let inv_r = (65536 * 16) / r.max(1);
                    let cosine = (((dx * dir.0 + dy * dir.1) >> 4) * inv_r) >> 12;
                    ((((cosine - cosine_at_end) * (r / 16)) >> 4) * sharpen) >> 8
                }
            };
            let cover = radial * (inside.clamp(-128, 128) + 128) >> 8;
            if cover > 0 {
                blend(line, px as usize, color, cover as u32);
            }
        }
    }
}

/// Lays `color` over a pixel; `cover` is 0 (not at all) to 256 (fully).
#[inline(always)]
fn blend(line: &mut [u8], x: usize, color: Rgb, cover: u32) {
    let v = ((line[x * 2] as u32) << 8) | line[x * 2 + 1] as u32;
    let under = ((v >> 8) & 0xF8, (v >> 3) & 0xFC, (v << 3) & 0xF8);
    let mix = |a: u32, b: u8| (a * (256 - cover) + b as u32 * cover) >> 8;
    let (r, g, b) = (mix(under.0, color.0), mix(under.1, color.1), mix(under.2, color.2));
    let out = ((r & 0xF8) << 8) | ((g & 0xFC) << 3) | (b >> 3);
    line[x * 2] = (out >> 8) as u8;
    line[x * 2 + 1] = out as u8;
}

fn isqrt(n: u32) -> u32 {
    if n < 2 {
        return n;
    }
    let mut x = n;
    let mut y = (x + 1) / 2;
    while y < x {
        x = y;
        y = (x + n / x) / 2;
    }
    x
}

/// Sine and cosine of an angle given in turns.
pub fn sin_cos(turns: f32) -> (f32, f32) {
    (sine(turns), sine(turns + 0.25))
}

fn sine(turns: f32) -> f32 {
    // into -0.5 ..= 0.5 turns, then a parabola with one correction: within 0.1 %
    let t = turns - floor(turns + 0.5);
    let y = 8.0 * t - 16.0 * t * t.abs();
    0.225 * (y * y.abs() - y) + y
}

fn floor(x: f32) -> f32 {
    let whole = x as i32 as f32;
    if whole > x { whole - 1.0 } else { whole }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn sine_is_close() {
        for (turns, want) in [(0.0, 0.0), (0.25, 1.0), (0.5, 0.0), (0.75, -1.0), (1.125, 0.7071), (-0.25, -1.0)] {
            assert!((sine(turns) - want).abs() < 0.002, "{turns}: {}", sine(turns));
        }
    }

    #[test]
    fn square_roots() {
        for n in [0u32, 1, 2, 15, 16, 17, 32400, 1_000_000] {
            let r = isqrt(n);
            assert!(r * r <= n && (r + 1) * (r + 1) > n, "{n}: {r}");
        }
    }

    #[test]
    fn a_full_ring_is_drawn_all_round() {
        let mut scene = Scene::new();
        scene.ring(100.0, 110.0, (255, 255, 255));
        let mut buf = alloc::vec![0u8; W * 2];
        scene.render(180, 1, &mut buf, &[]);
        let lit = |x: usize| buf[x * 2] != 0;
        assert!(lit(180 - 105) && lit(180 + 105));
        assert!(!lit(180) && !lit(180 - 120) && !lit(180 + 90));
    }

    #[test]
    fn an_arc_at_the_top_is_not_at_the_bottom() {
        let mut scene = Scene::new();
        scene.arc(100.0, 110.0, 0.0, 0.1, (255, 255, 255));
        let mut buf = alloc::vec![0u8; W * 2];
        scene.render(180 - 105, 1, &mut buf, &[]);
        assert!(buf[180 * 2] != 0);
        scene.render(180 + 105, 1, &mut buf, &[]);
        assert!(buf[180 * 2] == 0);
    }
}
