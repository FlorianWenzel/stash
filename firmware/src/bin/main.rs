//! The knob of the stash station.
//!
//! Turn to a box number, tap the glass, and the camera takes a photo of what
//! is on the tray. A moment later the knob shows what the server made of it:
//! tap to keep it, turn to see the other guesses, hold a finger on the glass
//! to throw it away. Left alone, it is kept after ten seconds.
//!
//! What the screens look like is in `ui.rs`, the Wi-Fi and the server
//! connection in `net.rs`, the hardware in `board.rs`.

#![no_std]
#![no_main]

extern crate alloc;

use alloc::format;
use alloc::string::String;
use alloc::vec;
use alloc::vec::Vec;
use core::cell::RefCell;
use core::sync::atomic::{AtomicI32, AtomicU32, Ordering};

use critical_section::Mutex;
use embassy_executor::Spawner;
use embassy_time::{Duration, Instant, Timer};
use esp_backtrace as _;
use esp_hal::clock::CpuClock;
use esp_hal::gpio::{Event, Input, InputConfig, Io, Level, Output, OutputConfig, Pull};
use esp_hal::i2c::master::{Config as I2cConfig, I2c};
use esp_hal::i2s::master::{I2s, PdmConfig, PdmRxConfig, PdmSlotMode};
use esp_hal::spi::Mode as SpiMode;
use esp_hal::spi::master::{Config as SpiConfig, Spi};
use esp_hal::time::Rate;
use esp_hal::timer::timg::TimerGroup;
use esp_hal::{dma_rx_buffer, dma_rx_stream_buffer, dma_tx_buffer};
use knob::board::{Feel, Hands, Lcd};
use knob::net;
use knob::paint::{H, W};
use knob::proto::{self, BoxInfo, Capture, FoundItem, Incoming, Shelf};
use knob::ui::{self, Screen};
use log::info;
use qrcodegen_no_heap::{QrCode, QrCodeEcc, Version};

esp_bootloader_esp_idf::esp_app_desc!();

/// The picture goes to the display in strips of this many rows.
const STRIP_ROWS: usize = 40;
/// Set to -1 if the numbers go down when the knob is turned clockwise.
const KNOB_DIRECTION: i32 = 1;

const FRAME: Duration = Duration::from_millis(40);
/// A touch shorter than this is a tap.
const TAP: Duration = Duration::from_millis(300);
/// On the shelf, a finger resting this long starts a question by voice.
const LISTEN_AFTER: Duration = Duration::from_millis(350);
/// A question is cut off after this long.
const LISTEN_LIMIT: Duration = Duration::from_secs(9);
/// Sound goes to the server in pieces of this many bytes.
const SOUND_PIECE: usize = 3200;
/// Holding a finger down this long starts the "throw away" ring...
const HOLD_STARTS: Duration = Duration::from_millis(250);
/// ...and this long throws the item away.
const HOLD_ENDS: Duration = Duration::from_millis(1000);
/// A result nobody touches is kept after this long.
const KEEP_AFTER: Duration = Duration::from_secs(10);
/// Give up waiting for the server's answer to a capture.
const BUSY_LIMIT: Duration = Duration::from_secs(45);

enum Mode {
    Select,
    Busy { number: u32, thinking: bool, since: Instant },
    Result { capture: Capture, choice: usize, since: Instant },
    Stored { number: u32, short: String, since: Instant },
    Discarded { since: Instant },
    Failed { error: String, since: Instant },
    /// A question is being spoken.
    Listening { since: Instant },
    /// The question is with the server.
    Searching { since: Instant },
    /// What was found; the knob turns through it.
    Found { items: Vec<FoundItem>, index: usize, since: Instant },
    NotFound { heard: String, why: String, since: Instant },
}

/// The name and detail of guess `choice` (0 is the first one).
fn guess(capture: &Capture, choice: usize) -> (&str, &str) {
    match choice.checked_sub(1).and_then(|i| capture.alternatives.get(i)) {
        Some(other) => (&other.short_name, &other.detail),
        None => (&capture.short_name, &capture.detail),
    }
}

/// The code a phone scans to join the knob's own hotspot.
fn hotspot_code() -> (i32, Vec<bool>) {
    const LARGEST: Version = Version::new(6);
    let join = format!("WIFI:T:WPA;S:{};P:{};;", net::HOTSPOT_NAME, net::HOTSPOT_PASSWORD);
    let mut scratch = [0u8; LARGEST.buffer_len()];
    let mut squares = [0u8; LARGEST.buffer_len()];
    match QrCode::encode_text(
        &join,
        &mut scratch,
        &mut squares,
        QrCodeEcc::Low,
        Version::MIN,
        LARGEST,
        None,
        true,
    ) {
        Ok(code) => {
            let side = code.size();
            (side, (0..side * side).map(|i| code.get_module(i % side, i / side)).collect())
        }
        Err(_) => (0, Vec::new()),
    }
}

/// Steps of the knob since power-up: up for one way, down for the other.
static KNOB_STEPS: AtomicI32 = AtomicI32::new(0);
/// The knob's two lines, for the interrupt handler.
static KNOB_LINES: Mutex<RefCell<Option<[Input<'static>; 2]>>> = Mutex::new(RefCell::new(None));
/// For each line: when it went low (microseconds), and whether that is a
/// step still to be made up our minds about, or one already counted.
static KNOB_FELL: [AtomicU32; 2] = [AtomicU32::new(0), AtomicU32::new(0)];
static KNOB_STATE: [AtomicU32; 2] = [AtomicU32::new(IDLE), AtomicU32::new(IDLE)];
const IDLE: u32 = 0;
const LOW: u32 = 1;
const COUNTED: u32 = 2;
/// A line has to stay low this long to be a step.
const KNOB_HOLD_US: u32 = 2000;

fn micros() -> u32 {
    esp_hal::time::Instant::now().duration_since_epoch().as_micros() as u32
}

/// The knob is not the usual kind of encoder. Each step one way pulls one
/// line low for 10 to 200 milliseconds, each step the other way the other
/// line. Two things get in the way: the contacts bounce for a millisecond or
/// two, and when one line is let go the other shows a burst of spikes a few
/// microseconds long. So a step is a line that stays low for two
/// milliseconds; anything shorter is forgotten.
///
/// This runs on every change of either line. A step is counted here when
/// the line comes up again after long enough, or sooner by `knob_settle`,
/// whichever sees it first.
#[esp_hal::handler]
fn on_knob() {
    let now = micros();
    critical_section::with(|cs| {
        let mut lines = KNOB_LINES.borrow_ref_mut(cs);
        let Some(lines) = lines.as_mut() else { return };
        for (i, line) in lines.iter_mut().enumerate() {
            if !line.is_interrupt_set() {
                continue;
            }
            line.clear_interrupt();
            let state = KNOB_STATE[i].load(Ordering::Relaxed);
            if line.is_low() {
                if state == IDLE {
                    KNOB_FELL[i].store(now, Ordering::Relaxed);
                    KNOB_STATE[i].store(LOW, Ordering::Relaxed);
                }
            } else {
                if state == LOW && now.wrapping_sub(KNOB_FELL[i].load(Ordering::Relaxed)) >= KNOB_HOLD_US {
                    KNOB_STEPS.fetch_add(if i == 0 { 1 } else { -1 }, Ordering::Relaxed);
                }
                KNOB_STATE[i].store(IDLE, Ordering::Relaxed);
            }
        }
    });
}

/// Counts a step whose line has now been low for long enough, without
/// waiting for it to come up again. Called often from the main loop, so that
/// the number follows the hand.
fn knob_settle() {
    let now = micros();
    critical_section::with(|cs| {
        let lines = KNOB_LINES.borrow_ref(cs);
        let Some(lines) = lines.as_ref() else { return };
        for (i, line) in lines.iter().enumerate() {
            if KNOB_STATE[i].load(Ordering::Relaxed) == LOW
                && line.is_low()
                && now.wrapping_sub(KNOB_FELL[i].load(Ordering::Relaxed)) >= KNOB_HOLD_US
            {
                KNOB_STEPS.fetch_add(if i == 0 { 1 } else { -1 }, Ordering::Relaxed);
                KNOB_STATE[i].store(COUNTED, Ordering::Relaxed);
            }
        }
    });
}

type MicLine = esp_hal::i2s::master::I2sRx<'static, esp_hal::Blocking>;
type MicBuffer = esp_hal::dma::DmaRxStreamBuf;
type MicRunning = esp_hal::i2s::master::I2sRxDmaTransfer<'static, esp_hal::Blocking, MicBuffer>;

/// The microphone. It runs only while a question is asked: left running, it
/// stops by itself the first time nobody empties its buffer for a quarter
/// of a second, and stays stopped.
enum Mic {
    Missing,
    Resting(MicLine, MicBuffer),
    Running(MicRunning),
}

/// Sets the microphone up: 16 000 samples a second of 16 bits, which the
/// chip makes of the microphone's bit stream by itself. Both of the two
/// channels carry the same sound. (These are functions of their own: built
/// into `main`, the compiler trips over them.)
#[inline(never)]
fn mic_setup(
    i2s: esp_hal::peripherals::I2S0<'static>,
    dma: esp_hal::peripherals::DMA_CH1<'static>,
    clock: esp_hal::peripherals::GPIO45<'static>,
    data: esp_hal::peripherals::GPIO46<'static>,
) -> Mic {
    let config = PdmConfig::rx_only(PdmRxConfig::new_pcm_default(Rate::from_hz(16_000), PdmSlotMode::Stereo));
    match I2s::new_pdm(i2s, dma, config) {
        Ok(i2s) => Mic::Resting(
            i2s.i2s_rx.with_clk(clock).with_din(data).build(),
            dma_rx_stream_buffer!(4 * 4092, 1024),
        ),
        Err(error) => {
            log::warn!("the microphone could not be set up: {error:?}");
            Mic::Missing
        }
    }
}

/// Starts listening.
#[inline(never)]
fn mic_start(mic: Mic) -> Mic {
    match mic {
        Mic::Resting(line, buffer) => match line.read(buffer) {
            Ok(running) => Mic::Running(running),
            Err((error, line, buffer)) => {
                log::warn!("the microphone did not start: {error:?}");
                Mic::Resting(line, buffer)
            }
        },
        other => other,
    }
}

/// Stops listening.
#[inline(never)]
fn mic_stop(mic: Mic) -> Mic {
    match mic {
        Mic::Running(running) => {
            let (line, buffer) = running.stop();
            Mic::Resting(line, buffer)
        }
        other => other,
    }
}

#[esp_rtos::main]
async fn main(spawner: Spawner) -> ! {
    esp_println::logger::init_logger_from_env();
    let p = esp_hal::init(esp_hal::Config::default().with_cpu_clock(CpuClock::max()));

    // Memory for the Wi-Fi driver, the server's messages and the pictures' shapes.
    esp_alloc::heap_allocator!(#[esp_hal::ram(reclaimed)] size: 64 * 1024);
    esp_alloc::heap_allocator!(size: 96 * 1024);

    let timg0 = TimerGroup::new(p.TIMG0);
    esp_rtos::start(timg0.timer0, p.FROM_CPU_INTR0);

    // Display
    let out = OutputConfig::default();
    let mut backlight = Output::new(p.GPIO47, Level::Low, out);
    let mut reset = Output::new(p.GPIO21, Level::High, out);
    let cs = Output::new(p.GPIO14, Level::High, out);
    let spi = Spi::new(
        p.SPI2,
        SpiConfig::default().with_frequency(Rate::from_mhz(40)).with_mode(SpiMode::_0),
    )
    .expect("display bus")
    .with_sck(p.GPIO13)
    .with_sio0(p.GPIO15)
    .with_sio1(p.GPIO16)
    .with_sio2(p.GPIO17)
    .with_sio3(p.GPIO18)
    .with_dma(p.DMA_CH0)
    .with_buffers(
        dma_rx_buffer!(4).expect("display buffer"),
        dma_tx_buffer!(STRIP_ROWS * W * 2).expect("display buffer"),
    );
    let mut lcd = Lcd::new(spi, cs);
    lcd.start(&mut reset);

    // Touch and vibration
    let i2c = I2c::new(p.I2C0, I2cConfig::default().with_frequency(Rate::from_khz(400)))
        .expect("touch bus")
        .with_sda(p.GPIO11)
        .with_scl(p.GPIO12);
    let mut hands = Hands::new(i2c);

    // Microphone, for questions asked by voice
    let mut mic = mic_setup(p.I2S0, p.DMA_CH1, p.GPIO45, p.GPIO46);
    let mut sound: Vec<u8> = Vec::new();
    let mut sound_sent = 0usize;

    // The knob: see `on_knob` below.
    let pull_up = InputConfig::default().with_pull(Pull::Up);
    let mut line_a = Input::new(p.GPIO8, pull_up);
    let mut line_b = Input::new(p.GPIO7, pull_up);
    let mut io = Io::new(p.IO_MUX);
    io.set_interrupt_handler(on_knob);
    line_a.listen(Event::AnyEdge);
    line_b.listen(Event::AnyEdge);
    critical_section::with(|cs| {
        KNOB_LINES.borrow_ref_mut(cs).replace([line_a, line_b]);
    });

    // Wi-Fi, the setup hotspot and the connection to the server run
    // alongside the loop below.
    let home_network = net::start(spawner, p.WIFI, p.FLASH);
    info!("knob started");

    let (code_side, code) = hotspot_code();
    let hotspot = format!("{}  ·  {}", net::HOTSPOT_NAME, net::HOTSPOT_PASSWORD);
    let mut strip = vec![0u8; STRIP_ROWS * W * 2];

    // What the server has told us.
    let mut boxes: Vec<BoxInfo> = Vec::new();
    // The shelf, if the server knows of one: then the knob goes through its
    // places, and place n holds box n + 1.
    let mut shelf: Option<Shelf> = None;
    let mut counts: Vec<u32> = Vec::new();
    let mut camera = false;
    let mut have_boxes = false;
    // Where the knob stands: an index into `boxes`, or one past the end for
    // "a new box". `chosen` is the same as a box number, to find the place
    // again when the list changes.
    let mut place = 0usize;
    let mut chosen: Option<u32> = None;

    let mut mode = Mode::Select;
    let mut was_online = false;
    let mut last_steps = KNOB_STEPS.load(Ordering::Relaxed);
    let mut pressed: Option<Instant> = None;
    let mut dirty = true;
    let mut drawn = Instant::now();
    let mut lit = false;
    let started = Instant::now();

    loop {
        let now = Instant::now();
        let online = net::server_reached();
        if online != was_online {
            was_online = online;
            dirty = true;
            if !online {
                // Whatever was going on, the server no longer tells us about it.
                mode = Mode::Select;
            }
        }

        // The knob
        knob_settle();
        let count = KNOB_STEPS.load(Ordering::Relaxed);
        let turned = count.wrapping_sub(last_steps) * KNOB_DIRECTION;
        last_steps = count;

        // The glass: a tap is a short touch, noticed when the finger lifts
        let touching = hands.touched();
        let mut tapped = false;
        match (pressed, touching) {
            (None, true) => pressed = Some(now),
            (Some(since), false) => {
                tapped = now - since < TAP;
                pressed = None;
                dirty = true;
            }
            _ => {}
        }
        let held = pressed.map_or(Duration::from_ticks(0), |since| now - since);

        // What the microphone hears while a question is asked goes to the
        // server, one channel of the two.
        if let Mic::Running(running) = &mut mic {
            let mut heard = [0u8; 2048];
            loop {
                let ready = running.available_bytes().min(heard.len()) & !3;
                if ready == 0 {
                    break;
                }
                let got = running.pop(&mut heard[..ready]);
                if got == 0 {
                    break;
                }
                for both in heard[..got & !3].chunks_exact(4) {
                    sound.extend_from_slice(&both[..2]);
                }
                while sound.len() >= SOUND_PIECE {
                    let rest = sound.split_off(SOUND_PIECE);
                    net::sound(core::mem::replace(&mut sound, rest));
                    sound_sent += SOUND_PIECE;
                }
            }
        }

        net::say_waiting();

        // The server
        while let Ok(message) = net::FROM_SERVER.try_receive() {
            dirty = true;
            match message {
                Incoming::Boxes { boxes: list, recent, shelf: told } => {
                    boxes = list;
                    shelf = told.filter(|s| s.columns > 0 && s.rows > 0 && s.columns * s.rows <= 144);
                    if !have_boxes {
                        have_boxes = true;
                        chosen = recent.first().copied().or(boxes.first().map(|b| b.id));
                    }
                    match shelf {
                        Some(shelf) => {
                            let places = shelf.columns * shelf.rows;
                            place = (chosen.unwrap_or(1).max(1) as usize - 1).min(places - 1);
                            chosen = Some(place as u32 + 1);
                            counts = (1..=places as u32)
                                .map(|number| boxes.iter().find(|b| b.id == number).map_or(0, |b| b.count))
                                .collect();
                        }
                        None => {
                            place = match chosen {
                                Some(number) => boxes.iter().position(|b| b.id == number).unwrap_or(0),
                                None => boxes.len(),
                            };
                        }
                    }
                }
                Incoming::Camera { online } => camera = online,
                Incoming::Capture(capture) => match capture.state.as_str() {
                    "waiting" | "processing" => {
                        let since = match mode {
                            Mode::Busy { since, .. } => since,
                            _ => now,
                        };
                        if matches!(mode, Mode::Select | Mode::Busy { .. }) {
                            chosen = Some(capture.number);
                            mode = Mode::Busy {
                                number: capture.number,
                                thinking: capture.state == "processing",
                                since,
                            };
                        }
                    }
                    "done" => {
                        if matches!(mode, Mode::Select | Mode::Busy { .. }) {
                            chosen = Some(capture.number);
                            hands.feel(Feel::Click);
                            mode = Mode::Result { capture, choice: 0, since: now };
                        }
                    }
                    "failed" => {
                        if matches!(mode, Mode::Busy { .. }) {
                            hands.feel(Feel::Buzz);
                            mode = Mode::Failed { error: capture.error, since: now };
                        }
                    }
                    _ => {}
                },
                Incoming::Found { heard, items, error } => {
                    info!("answer: heard {heard:?}, {} items, error {error:?}", items.len());
                    if matches!(mode, Mode::Searching { .. } | Mode::Listening { .. }) {
                        if !items.is_empty() {
                            hands.feel(Feel::Click);
                            mode = Mode::Found { items, index: 0, since: now };
                        } else if error == "too short" {
                            mode = Mode::Select; // a finger that only rested a moment
                        } else {
                            hands.feel(Feel::Buzz);
                            let why = if error.is_empty() { String::from("nothing found") } else { error };
                            mode = Mode::NotFound { heard, why, since: now };
                        }
                    }
                }
                Incoming::Pong | Incoming::Unknown => {}
            }
        }

        // What turning, tapping and time do in each mode
        let mut next: Option<Mode> = None;
        match &mut mode {
            Mode::Select => {
                if turned != 0 && online {
                    let last = match shelf {
                        Some(shelf) => (shelf.columns * shelf.rows) as i32 - 1,
                        None => boxes.len() as i32, // one past the end: a new box
                    };
                    let to = (place as i32 + turned).clamp(0, last) as usize;
                    if to != place {
                        place = to;
                        chosen = match shelf {
                            Some(_) => Some(place as u32 + 1),
                            None => boxes.get(place).map(|b| b.id),
                        };
                        hands.feel(Feel::Tick);
                        dirty = true;
                    }
                }
                if held >= LISTEN_AFTER && online && !matches!(mic, Mic::Missing) {
                    net::say(proto::listen());
                    sound_sent = 0;
                    mic = mic_start(core::mem::replace(&mut mic, Mic::Missing));
                    sound.clear();
                    hands.feel(Feel::Click);
                    next = Some(Mode::Listening { since: now });
                } else if tapped && online {
                    net::say(proto::capture(chosen));
                    hands.feel(Feel::Click);
                    next = Some(Mode::Busy { number: chosen.unwrap_or(0), thinking: false, since: now });
                }
            }
            Mode::Busy { since, .. } => {
                if now - *since > BUSY_LIMIT {
                    hands.feel(Feel::Buzz);
                    next = Some(Mode::Failed { error: String::from("no answer"), since: now });
                }
            }
            Mode::Result { capture, choice, since } => {
                let choices = 1 + capture.alternatives.len();
                if turned != 0 && choices > 1 {
                    *choice = (*choice as i32 + turned).rem_euclid(choices as i32) as usize;
                    *since = now; // looking at another guess: start the ten seconds again
                    hands.feel(Feel::Tick);
                    dirty = true;
                }
                if held >= HOLD_ENDS {
                    net::say(proto::discard(&capture.id));
                    hands.feel(Feel::Buzz);
                    pressed = None;
                    next = Some(Mode::Discarded { since: now });
                } else if tapped || (pressed.is_none() && now - *since > KEEP_AFTER) {
                    net::say(proto::accept(&capture.id, *choice));
                    hands.feel(Feel::Click);
                    next = Some(Mode::Stored {
                        number: capture.number,
                        short: String::from(guess(capture, *choice).0),
                        since: now,
                    });
                }
            }
            Mode::Listening { since } => {
                if pressed.is_none() || now - *since > LISTEN_LIMIT {
                    if !sound.is_empty() {
                        net::sound(core::mem::take(&mut sound));
                    }
                    net::say(proto::search());
                    mic = mic_stop(core::mem::replace(&mut mic, Mic::Missing));
                    info!("question of {} ms, {} bytes of sound", (now - *since).as_millis(), sound_sent + sound.len());
                    pressed = None;
                    next = Some(Mode::Searching { since: now });
                }
            }
            Mode::Searching { since } => {
                if now - *since > Duration::from_secs(30) {
                    hands.feel(Feel::Buzz);
                    next = Some(Mode::Failed { error: String::from("no answer"), since: now });
                }
            }
            Mode::Found { items, index, since } => {
                if turned != 0 && items.len() > 1 {
                    *index = (*index as i32 + turned).rem_euclid(items.len() as i32) as usize;
                    *since = now;
                    hands.feel(Feel::Tick);
                    dirty = true;
                }
                if tapped || now - *since > Duration::from_secs(40) {
                    // back to the shelf, standing at the box that was found
                    let number = items[*index].number;
                    chosen = Some(number);
                    place = match shelf {
                        Some(shelf) => (number.max(1) as usize - 1).min(shelf.columns * shelf.rows - 1),
                        None => boxes.iter().position(|b| b.id == number).unwrap_or(place),
                    };
                    chosen = match shelf {
                        Some(_) => Some(place as u32 + 1),
                        None => chosen,
                    };
                    next = Some(Mode::Select);
                }
            }
            Mode::NotFound { since, .. } => {
                if tapped || now - *since > Duration::from_secs(6) {
                    next = Some(Mode::Select);
                }
            }
            Mode::Stored { since, .. } => {
                if tapped || now - *since > Duration::from_millis(1600) {
                    next = Some(Mode::Select);
                }
            }
            Mode::Discarded { since } => {
                if tapped || now - *since > Duration::from_millis(1200) {
                    next = Some(Mode::Select);
                }
            }
            Mode::Failed { since, .. } => {
                if tapped || now - *since > Duration::from_secs(4) {
                    next = Some(Mode::Select);
                }
            }
        }
        if let Some(next) = next {
            mode = next;
            dirty = true;
        }

        // Draw, if something changed or something on the screen moves
        let moving = !online
            || matches!(mode, Mode::Busy { .. } | Mode::Result { .. } | Mode::Listening { .. } | Mode::Searching { .. });
        if (dirty || moving) && (now - drawn >= FRAME || !lit) {
            let spin = (now - started).as_millis() as f32 / 1400.0;
            let screen = if net::setup_mode() && !online {
                Screen::Setup { side: code_side, dark: &code, hotspot: &hotspot }
            } else if !online || !have_boxes {
                let what = if home_network.is_config_up() { "reaching the server" } else { "joining Wi-Fi" };
                Screen::Connecting { spin, what }
            } else {
                match &mode {
                    Mode::Select if shelf.is_some() => {
                        let shelf = shelf.unwrap_or(Shelf { columns: 1, rows: 1 });
                        Screen::Shelf { columns: shelf.columns, rows: shelf.rows, counts: &counts, chosen: place, camera }
                    }
                    Mode::Select => {
                        let here = boxes.get(place);
                        Screen::Select {
                            number: here.map(|b| b.id),
                            name: here.map_or("", |b| b.name.as_str()),
                            count: here.map_or(0, |b| b.count),
                            place,
                            places: boxes.len() + 1,
                            camera,
                        }
                    }
                    Mode::Busy { number, thinking, .. } => Screen::Busy { number: *number, thinking: *thinking, spin },
                    Mode::Result { capture, choice, since } => {
                        let (short, detail) = guess(capture, *choice);
                        let hold = if held > HOLD_STARTS {
                            (held - HOLD_STARTS).as_millis() as f32 / (HOLD_ENDS - HOLD_STARTS).as_millis() as f32
                        } else {
                            0.0
                        };
                        Screen::Result {
                            number: capture.number,
                            short,
                            detail,
                            choice: *choice,
                            choices: 1 + capture.alternatives.len(),
                            left: 1.0 - (now - *since).as_millis() as f32 / KEEP_AFTER.as_millis() as f32,
                            hold,
                        }
                    }
                    Mode::Stored { number, short, .. } => Screen::Stored { number: *number, short },
                    Mode::Listening { since } => Screen::Listening { spin: (now - *since).as_millis() as f32 / 1200.0 },
                    Mode::Searching { .. } => Screen::Searching { spin },
                    Mode::Found { items, index, .. } => {
                        let item = &items[*index];
                        Screen::Found {
                            short: &item.short_name,
                            detail: &item.detail,
                            number: item.number,
                            index: *index,
                            total: items.len(),
                            columns: shelf.map_or(0, |s| s.columns),
                            rows: shelf.map_or(0, |s| s.rows),
                            counts: &counts,
                        }
                    }
                    Mode::NotFound { heard, why, .. } => Screen::NotFound { heard, why },
                    Mode::Discarded { .. } => Screen::Discarded,
                    Mode::Failed { error, .. } => Screen::Failed { error },
                }
            };
            let scene = ui::scene(&screen);
            for i in 0..H / STRIP_ROWS {
                scene.render(i * STRIP_ROWS, STRIP_ROWS, &mut strip);
                lcd.pixels(i == 0, &strip);
                knob_settle();
                // let the Wi-Fi have a turn between strips
                embassy_futures::yield_now().await;
            }
            if !lit {
                backlight.set_high();
                lit = true;
            }
            drawn = now;
            dirty = false;
        }

        Timer::after(Duration::from_millis(4)).await;
    }
}
