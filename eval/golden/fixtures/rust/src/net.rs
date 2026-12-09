use crate::codec::{Decoder, FrameCodec};

macro_rules! trace_exec {
    ($call:expr) => {
        $call
    };
}

pub fn read_loop(codec: &FrameCodec, buf: &[u8]) -> usize {
    trace_exec!(codec.decode(buf))
}
