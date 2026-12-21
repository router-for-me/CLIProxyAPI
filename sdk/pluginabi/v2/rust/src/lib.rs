pub mod contract;
#[repr(C)]
#[derive(Clone, Copy)]
pub struct View { pub ptr: *const u8, pub len: u64 }
impl From<&[u8]> for View {
    fn from(bytes: &[u8]) -> Self { Self { ptr: bytes.as_ptr(), len: bytes.len() as u64 } }
}
#[repr(C)]
pub struct Frame { pub size: u32, pub kind: u32, pub flags: u32, pub count: u32, pub metadata: View, pub segments: *const View }
pub type Reply = unsafe extern "system" fn(u64, *const Frame) -> i32;
pub type Call = unsafe extern "system" fn(u64, u32, *const Frame, Reply, u64) -> i32;
#[repr(C)]
#[derive(Clone, Copy)]
pub struct Host { pub version: u32, pub size: u32, pub features: u64, pub instance: u64, pub call: Option<Call> }
#[repr(C)]
pub struct Plugin { pub api: Host, pub shutdown: Option<unsafe extern "system" fn(u64)> }
/// # Safety
/// The caller must own all buffers for the lifetime of the input frame.
pub unsafe fn segment<'a>(frame: &'a Frame, r: &contract::SegmentRef) -> Option<&'a [u8]> {
    if frame.size < std::mem::size_of::<Frame>() as u32 || r.index >= frame.count || frame.segments.is_null() { return None; }
    let src = *frame.segments.add(r.index as usize);
    let end = r.offset.checked_add(r.length)?;
    if end > src.len || src.len > isize::MAX as u64 { return None; }
    if r.length == 0 { return Some(&[]); }
    if src.ptr.is_null() { return None; }
    Some(std::slice::from_raw_parts(src.ptr.add(r.offset as usize), r.length as usize))
}
/// # Safety
/// The reply and ticket must belong to the current synchronous invocation.
pub unsafe fn send(reply: Reply, ticket: u64, kind: u32, meta: &[u8], data: &[View]) -> i32 {
    let Ok(count) = u32::try_from(data.len()) else { return 1; };
    let frame = Frame { size: std::mem::size_of::<Frame>() as u32, kind, flags: 0, count, metadata: meta.into(), segments: data.as_ptr() };
    reply(ticket, &frame)
}
