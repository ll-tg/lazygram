// tonic's generated RPC signatures use the non-boxed Status error type.
#![allow(clippy::result_large_err)]

pub mod proto {
    tonic::include_proto!("lazygram.v1");
}

use proto::runtime_bridge_client::RuntimeBridgeClient;
use proto::{Envelope, TelegramRequest, TelegramResponse};
use tonic::transport::{Certificate, Channel, ClientTlsConfig, Endpoint, Identity};
use tonic::Status;

pub struct GoBridge {
    client: RuntimeBridgeClient<Channel>,
}

impl GoBridge {
    pub async fn connect_mtls(
        endpoint: &str,
        ca_pem: &[u8],
        client_cert_pem: &[u8],
        client_key_pem: &[u8],
        domain_name: &str,
    ) -> Result<Self, Box<dyn std::error::Error + Send + Sync>> {
        let tls = ClientTlsConfig::new()
            .ca_certificate(Certificate::from_pem(ca_pem))
            .identity(Identity::from_pem(client_cert_pem, client_key_pem))
            .domain_name(domain_name);
        let channel = Endpoint::from_shared(endpoint.to_owned())?
            .tls_config(tls)?
            .connect()
            .await?;
        Ok(Self {
            client: RuntimeBridgeClient::new(channel),
        })
    }

    pub async fn execute(&mut self, envelope: Envelope) -> Result<Envelope, Status> {
        Ok(self.client.execute(envelope).await?.into_inner())
    }

    pub async fn telegram(
        &mut self,
        method: impl Into<String>,
        parameters: Vec<u8>,
    ) -> Result<TelegramResponse, Status> {
        let request = TelegramRequest {
            method: method.into(),
            parameters,
        };
        Ok(self.client.telegram(request).await?.into_inner())
    }
}
