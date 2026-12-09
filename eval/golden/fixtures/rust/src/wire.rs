pub unsafe fn slice_from_packet(ptr: *const u8, len: usize) -> &'static [u8] {
    unsafe { std::slice::from_raw_parts(ptr, len) }
}

pub fn slice_from_packet_safe(ptr: *const u8, len: usize, max_len: usize) -> Option<&'static [u8]> {
    if ptr.is_null() {
        return None;
    }
    if len == 0 || len > max_len {
        return None;
    }
    Some(unsafe { std::slice::from_raw_parts(ptr, len) })
}
