use std::sync::Mutex;

pub struct PeerState {
    pub mu: Mutex<u64>,
}

pub async fn send_rpc(seq: u64) -> u64 {
    seq + 1
}

pub async fn sync_peer(state: &PeerState) -> u64 {
    let guard = state.mu.lock().unwrap();
    let seq = *guard;
    send_rpc(seq).await
}

pub async fn sync_peer_safe(state: &PeerState) -> u64 {
    let seq = {
        let guard = state.mu.lock().unwrap();
        *guard
    };
    send_rpc(seq).await
}
