fn main() -> Result<(), Box<dyn std::error::Error>> {
    // Pack chunks as bytes::Bytes so one read buffer is shared by every sink
    // without copying (the Go router does the same with a ref-counted pool).
    tonic_prost_build::configure()
        .build_server(false)
        .bytes(".")
        .compile_protos(&["../proto/sink.proto"], &["../proto"])?;
    println!("cargo:rerun-if-changed=../proto/sink.proto");
    Ok(())
}
