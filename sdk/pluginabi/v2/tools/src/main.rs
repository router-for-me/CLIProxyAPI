fn main() -> std::io::Result<()> {
    let mut config = prost_build::Config::new();
    config.out_dir(std::env::args().nth(1).expect("output directory"));
    config.compile_protos(&["contract.proto"], &["."])
}
