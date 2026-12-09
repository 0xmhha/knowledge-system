use my_crate::codec::FrameCodec;
use my_crate::net::read_loop;

fn make_codec(max_len: usize) -> FrameCodec {
    FrameCodec { max_len }
}

#[test]
fn test_read_loop_smoke() {
    assert_eq!(read_loop(&make_codec(64), &[1, 2, 3]), 3);
}
