fn main() {
    // linkall.x has to be the last linker script.
    println!("cargo:rustc-link-arg=-Tlinkall.x");
}
