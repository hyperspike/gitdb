//! Rust half of the router tee spike. Behaviour matches go/cmd/router:
//! accept a pack over HTTP, hash it, tee it to N sinks over gRPC client
//! streams with a bounded per-sink buffer, drop a sink whose buffer stays full
//! for --drop-after-ms, succeed if --quorum sinks prepare with a matching hash.
//!
//!   POST /push?mode=fsync|write|discard   body = pack bytes
//!   POST /apply                           fan out Apply to every sink

use std::collections::HashMap;
use std::sync::Arc;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use axum::Router;
use axum::body::Body;
use axum::extract::{Query, State};
use axum::http::StatusCode;
use axum::response::{IntoResponse, Response};
use axum::routing::post;
use bytes::{Bytes, BytesMut};
use clap::Parser;
use futures::StreamExt;
use futures::future::join_all;
use serde::Serialize;
use sha2::{Digest, Sha256};
use tokio::sync::mpsc::{self, error::TrySendError};
use tokio::task::JoinHandle;
use tokio_stream::wrappers::ReceiverStream;
use tonic::transport::{Channel, Endpoint};

pub mod pb {
    tonic::include_proto!("gitdb.spike.v1");
}
use pb::prepare_request::Msg;
use pb::sink_client::SinkClient;
use pb::{ApplyRequest, Mode, PrepareHeader, PrepareRequest, PrepareResponse};

const CHUNK: usize = 1 << 20;
const WINDOW: u32 = 64 << 20;

#[derive(Parser)]
struct Args {
    #[arg(long, default_value = "127.0.0.1:8080")]
    addr: String,
    #[arg(long, default_value = "127.0.0.1:9001,127.0.0.1:9002,127.0.0.1:9003")]
    sinks: String,
    #[arg(long, default_value_t = 2)]
    quorum: usize,
    #[arg(long, default_value_t = 64)]
    buf_mib: usize,
    #[arg(long, default_value_t = 5000)]
    drop_after_ms: u64,
}

/// One storage node: separate channels for bulk and control (design §10.2).
#[derive(Clone)]
struct Node {
    name: String,
    bulk: SinkClient<Channel>,
    ctrl: SinkClient<Channel>,
}

fn dial(addr: &str) -> Result<Node, tonic::transport::Error> {
    let uri = format!("http://{addr}");
    let bulk = Endpoint::from_shared(uri.clone())?
        .initial_stream_window_size(WINDOW)
        .initial_connection_window_size(WINDOW)
        .tcp_nodelay(true)
        .connect_lazy();
    let ctrl = Endpoint::from_shared(uri)?.tcp_nodelay(true).connect_lazy();
    Ok(Node {
        name: addr.to_string(),
        bulk: SinkClient::new(bulk).max_encoding_message_size(8 << 20),
        ctrl: SinkClient::new(ctrl),
    })
}

struct AppState {
    nodes: Vec<Node>,
    quorum: usize,
    buf_chunks: usize,
    drop_after: Duration,
    generation: AtomicU64,
    tx_seq: AtomicU64,
}

/// The sending half of one Prepare stream.
struct PackWriter {
    name: String,
    tx: Option<mpsc::Sender<Bytes>>,
    task: JoinHandle<Result<PrepareResponse, tonic::Status>>,
}

impl PackWriter {
    fn open(node: &Node, hdr: PrepareHeader, buf_chunks: usize) -> Self {
        let (tx, rx) = mpsc::channel::<Bytes>(buf_chunks);
        let mut client = node.bulk.clone();
        let head = futures::stream::once(async move {
            PrepareRequest { msg: Some(Msg::Header(hdr)) }
        });
        let body = ReceiverStream::new(rx).map(|b| PrepareRequest { msg: Some(Msg::Chunk(b)) });
        let task = tokio::spawn(async move {
            client.prepare(head.chain(body)).await.map(|r| r.into_inner())
        });
        PackWriter { name: node.name.clone(), tx: Some(tx), task }
    }
}

#[derive(Serialize, Default)]
struct PushResult {
    bytes: u64,
    sha256: String,
    prepared: usize,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    dropped: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    failed: Vec<String>,
    ms: u128,
}

enum Offer {
    Sent,
    Dropped,
    Closed,
}

/// Hand `chunk` to every live writer; drop the ones that stay full too long.
async fn fanout(ws: &mut Vec<PackWriter>, chunk: &Bytes, d: Duration, res: &mut PushResult) {
    let mut i = 0;
    while i < ws.len() {
        let tx = ws[i].tx.as_ref().expect("live writer has a sender");
        let outcome = match tx.try_send(chunk.clone()) {
            Ok(()) => Offer::Sent,
            Err(TrySendError::Full(c)) => match tokio::time::timeout(d, tx.send(c)).await {
                Ok(Ok(())) => Offer::Sent,
                Ok(Err(_)) => Offer::Closed,
                Err(_) => Offer::Dropped,
            },
            Err(TrySendError::Closed(_)) => Offer::Closed,
        };
        match outcome {
            Offer::Sent => i += 1,
            Offer::Dropped => {
                let w = ws.swap_remove(i);
                w.task.abort(); // cancels the RPC
                res.dropped.push(w.name);
            }
            Offer::Closed => {
                let mut w = ws.swap_remove(i);
                w.tx.take();
                let why = match w.task.await {
                    Ok(Err(s)) => s.message().to_string(),
                    _ => "stream closed".into(),
                };
                res.failed.push(format!("{}: {why}", w.name));
            }
        }
    }
}

fn abort_all(ws: Vec<PackWriter>) {
    for w in ws {
        w.task.abort();
    }
}

async fn push(
    State(st): State<Arc<AppState>>,
    Query(q): Query<HashMap<String, String>>,
    body: Body,
) -> Response {
    let start = Instant::now();
    let mode = match q.get("mode").map(String::as_str) {
        None | Some("fsync") => Mode::Fsync,
        Some("write") => Mode::Write,
        Some("discard") => Mode::Discard,
        Some(m) => return (StatusCode::BAD_REQUEST, format!("bad mode {m:?}")).into_response(),
    };
    let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos() as u64;
    let hdr = PrepareHeader {
        txid: format!("{:016x}", nanos ^ st.tx_seq.fetch_add(1, Ordering::Relaxed)),
        repo: "spike".into(),
        mode: mode as i32,
    };

    let mut ws: Vec<PackWriter> =
        st.nodes.iter().map(|n| PackWriter::open(n, hdr.clone(), st.buf_chunks)).collect();
    let mut res = PushResult::default();
    let mut hasher = Sha256::new();
    let mut buf = BytesMut::with_capacity(CHUNK);
    let mut stream = body.into_data_stream();

    while let Some(frame) = stream.next().await {
        let mut data = match frame {
            Ok(d) => d,
            Err(e) => {
                abort_all(ws);
                return (StatusCode::BAD_REQUEST, e.to_string()).into_response();
            }
        };
        while !data.is_empty() {
            let take = (CHUNK - buf.len()).min(data.len());
            buf.extend_from_slice(&data.split_to(take));
            if buf.len() == CHUNK {
                let chunk = buf.split().freeze();
                buf.reserve(CHUNK);
                hasher.update(&chunk);
                res.bytes += chunk.len() as u64;
                fanout(&mut ws, &chunk, st.drop_after, &mut res).await;
                if ws.len() < st.quorum {
                    abort_all(ws);
                    return (StatusCode::SERVICE_UNAVAILABLE, "below quorum during tee").into_response();
                }
            }
        }
    }
    if !buf.is_empty() {
        let chunk = buf.freeze();
        hasher.update(&chunk);
        res.bytes += chunk.len() as u64;
        fanout(&mut ws, &chunk, st.drop_after, &mut res).await;
    }

    let sum = hasher.finalize();
    res.sha256 = hex::encode(sum);
    for w in ws.iter_mut() {
        w.tx.take(); // end of stream -> CloseAndRecv
    }
    let verdicts = join_all(ws.into_iter().map(|w| async move { (w.name, w.task.await) })).await;
    for (name, v) in verdicts {
        match v {
            Ok(Ok(p)) if p.sha256.as_ref() == sum.as_slice() && p.bytes == res.bytes => res.prepared += 1,
            Ok(Ok(_)) => res.failed.push(format!("{name}: hash/size mismatch")),
            Ok(Err(s)) => res.failed.push(format!("{name}: {}", s.message())),
            Err(e) => res.failed.push(format!("{name}: {e}")),
        }
    }
    res.ms = start.elapsed().as_millis();

    let status = if res.prepared >= st.quorum { StatusCode::OK } else { StatusCode::SERVICE_UNAVAILABLE };
    (status, [("content-type", "application/json")], serde_json::to_string(&res).unwrap()).into_response()
}

async fn apply(State(st): State<Arc<AppState>>) -> Response {
    let generation = st.generation.fetch_add(1, Ordering::Relaxed) + 1;
    let calls = st.nodes.iter().map(|n| {
        let mut c = n.ctrl.clone();
        async move {
            let req = ApplyRequest { repo: "spike".into(), generation };
            tokio::time::timeout(Duration::from_secs(5), c.apply(req)).await
        }
    });
    let errs: Vec<String> = join_all(calls)
        .await
        .into_iter()
        .filter_map(|r| match r {
            Ok(Ok(_)) => None,
            Ok(Err(s)) => Some(s.message().to_string()),
            Err(_) => Some("deadline exceeded".into()),
        })
        .collect();
    if errs.is_empty() {
        StatusCode::NO_CONTENT.into_response()
    } else {
        (StatusCode::BAD_GATEWAY, errs.join("; ")).into_response()
    }
}

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args = Args::parse();
    let nodes = args.sinks.split(',').map(dial).collect::<Result<Vec<_>, _>>()?;
    let st = Arc::new(AppState {
        nodes,
        quorum: args.quorum,
        buf_chunks: args.buf_mib * (1 << 20) / CHUNK,
        drop_after: Duration::from_millis(args.drop_after_ms),
        generation: AtomicU64::new(0),
        tx_seq: AtomicU64::new(0),
    });
    let app = Router::new().route("/push", post(push)).route("/apply", post(apply)).with_state(st);
    let lis = tokio::net::TcpListener::bind(&args.addr).await?;
    eprintln!("rust router on {} -> {}", args.addr, args.sinks);
    axum::serve(lis, app).await?;
    Ok(())
}
