fn main() {
    println!("cargo:rerun-if-changed=proto/lazygram.proto");
    tonic_build::configure()
        .build_client(false)
        .build_server(true)
        .compile_protos(&["proto/lazygram.proto"], &["proto"])
        .expect("compile lazygram proto");
}
