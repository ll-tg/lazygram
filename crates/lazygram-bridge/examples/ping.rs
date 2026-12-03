use lazygram_bridge::{proto::Envelope, GoBridge};
use std::{env, fs};

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let endpoint = env::var("LAZYGRAM_GRPC_ENDPOINT")?;
    let ca = fs::read(env::var("LAZYGRAM_CA")?)?;
    let cert = fs::read(env::var("LAZYGRAM_CLIENT_CERT")?)?;
    let key = fs::read(env::var("LAZYGRAM_CLIENT_KEY")?)?;
    let mut client = GoBridge::connect_mtls(&endpoint, &ca, &cert, &key, "127.0.0.1").await?;
    let response = client
        .execute(Envelope {
            id: 7,
            kind: "ping".into(),
            payload: b"rust".to_vec(),
            trace_id: "integration".into(),
        })
        .await?;
    assert_eq!(response.kind, "executed:ping");
    assert_eq!(response.payload, b"rust");
    println!("rust-go gRPC mTLS bridge: PASS");
    Ok(())
}
