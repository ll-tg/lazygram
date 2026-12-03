fn main() {
    tonic_build::configure()
        .build_client(true)
        .build_server(false)
        .compile_protos(&["../../proto/lazygram.proto"], &["../../proto"])
        .expect("compile lazygram proto");
}
