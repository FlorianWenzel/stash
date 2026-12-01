//! The parts of the Waveshare ESP32-S3-Knob-Touch-LCD-1.8 the program uses:
//! the round display, the touch sensor and the vibration motor.
//!
//! Pins: display on QSPI (clock 13, data 15 to 18, chip select 14, reset 21,
//! backlight 47); touch sensor and motor driver on I2C (data 11, clock 12);
//! the knob on 8 and 7.

use esp_hal::Blocking;
use esp_hal::delay::Delay;
use esp_hal::gpio::Output;
use esp_hal::i2c::master::I2c;
use esp_hal::spi::master::{Address, Command, DataMode, SpiDma};
use log::warn;

use crate::st77916_init::{INIT, Op};

/// The display, an ST77916 with 360 x 360 pixels.
pub struct Lcd<'d> {
    pub spi: SpiDma<'d, Blocking>,
    pub cs: Output<'d>,
    failed: bool,
}

impl<'d> Lcd<'d> {
    pub fn new(spi: SpiDma<'d, Blocking>, cs: Output<'d>) -> Self {
        Self { spi, cs, failed: false }
    }

    /// Sends a command with its parameters, all on one data line.
    fn command(&mut self, command: u8, parameters: &[u8]) {
        let mut bytes = [0u8; 24];
        bytes[1] = command;
        bytes[3..3 + parameters.len()].copy_from_slice(parameters);
        self.cs.set_low();
        let sent = self.spi.half_duplex_write(
            DataMode::Single,
            Command::_8Bit(0x02, DataMode::Single),
            Address::None,
            0,
            &bytes[..3 + parameters.len()],
        );
        self.cs.set_high();
        self.check(sent.is_ok());
    }

    /// Sends pixels on four data lines. `first` starts at the top left;
    /// later calls go on where the one before stopped.
    pub fn pixels(&mut self, first: bool, pixels: &[u8]) {
        let address = if first { 0x002C00 } else { 0x003C00 };
        self.cs.set_low();
        let sent = self.spi.half_duplex_write(
            DataMode::Quad,
            Command::_8Bit(0x32, DataMode::Single),
            Address::_24Bit(address, DataMode::Single),
            0,
            pixels,
        );
        self.cs.set_high();
        self.check(sent.is_ok());
    }

    fn check(&mut self, ok: bool) {
        if !ok && !self.failed {
            self.failed = true;
            warn!("the display did not take what was sent");
        }
    }

    pub fn start(&mut self, reset: &mut Output<'_>) {
        let delay = Delay::new();
        reset.set_high();
        delay.delay_millis(100);
        reset.set_low();
        delay.delay_millis(120);
        reset.set_high();
        delay.delay_millis(120);
        for step in INIT {
            match step {
                Op::Cmd(command, parameters) => self.command(*command, parameters),
                Op::Delay(ms) => delay.delay_millis(*ms as u32),
            }
        }
        self.command(0x36, &[0x00]); // which way up; 0xC0 turns it half round
        self.command(0x2A, &[0, 0, 0x01, 0x67]); // columns 0 to 359
        self.command(0x2B, &[0, 0, 0x01, 0x67]); // rows 0 to 359
    }
}

const TOUCH: u8 = 0x15;
const MOTOR: u8 = 0x5A;

/// What the motor can do (effect numbers of the DRV2605).
#[derive(Clone, Copy)]
pub enum Feel {
    /// One step of the knob.
    Tick = 24,
    /// Something was taken.
    Click = 1,
    /// Something was thrown away, or went wrong.
    Buzz = 14,
}

/// Touch sensor (CST816) and motor driver (DRV2605), which share one bus.
pub struct Hands<'d> {
    i2c: I2c<'d, Blocking>,
}

impl<'d> Hands<'d> {
    pub fn new(mut i2c: I2c<'d, Blocking>) -> Self {
        let steps: [[u8; 2]; 3] = [[0x01, 0x00], [0x1D, 0xA8], [0x1A, 0x05]];
        if !steps.iter().all(|step| i2c.write(MOTOR, step).is_ok()) {
            warn!("the vibration motor does not answer");
        }
        Self { i2c }
    }

    pub fn feel(&mut self, feel: Feel) {
        let _ = self.i2c.write(MOTOR, &[0x04, feel as u8]);
        let _ = self.i2c.write(MOTOR, &[0x05, 0x00]);
        let _ = self.i2c.write(MOTOR, &[0x0C, 0x01]);
    }

    /// True while a finger is on the glass. The sensor sleeps when nothing
    /// touches it and then does not answer, which also means "no finger".
    pub fn touched(&mut self) -> bool {
        let mut fingers = [0u8; 1];
        self.i2c.write_read(TOUCH, &[0x02], &mut fingers).is_ok() && (1..6).contains(&fingers[0])
    }
}
