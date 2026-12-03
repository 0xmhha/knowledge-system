pub trait Decoder {
    fn decode(&self, buf: &[u8]) -> usize;
}

pub struct FrameCodec {
    pub max_len: usize,
}

impl FrameCodec {
    pub fn check_bounds(&self, n: usize) -> bool {
        n <= self.max_len
    }
}

impl Decoder for FrameCodec {
    fn decode(&self, buf: &[u8]) -> usize {
        if self.check_bounds(buf.len()) {
            buf.len()
        } else {
            0
        }
    }
}
