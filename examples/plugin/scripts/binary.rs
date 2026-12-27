use cliproxy_abi_v2::{send, Frame, Host, Plugin, Reply, View};
use std::mem::size_of;

#[no_mangle]
pub unsafe extern "system" fn cliproxy_plugin_init_v2(host: *const Host, plugin: *mut Plugin) -> i32 {
    if host.is_null() || plugin.is_null() || (*host).version != 2 ||
        (*host).size < size_of::<Host>() as u32 || (*plugin).api.size < size_of::<Plugin>() as u32 ||
        (*host).features >> 32 != 0 || (*host).call.is_none() { return 1; }
    let client = Box::into_raw(Box::new(*host));
    *plugin = Plugin { api: Host { version: 2, size: size_of::<Plugin>() as u32,
        features: 0, instance: client as u64, call: Some(invoke_v2) }, shutdown: Some(stop_v2) };
    0
}
unsafe extern "system" fn stop_v2(id: u64) { drop(Box::from_raw(id as *mut Host)); }
unsafe extern "system" fn discard_v2(_: u64, frame: *const Frame) -> i32 {
    if !frame.is_null() && (*frame).kind == 2 { 0 } else { 1 }
}
#[allow(dead_code)]
unsafe fn callback_v2(id: u64, method: u32, bytes: &[u8]) {
    let host = &*(id as *const Host);
    let request = Frame { size: size_of::<Frame>() as u32, kind: 1, flags: 0, count: 0,
        metadata: bytes.into(), segments: std::ptr::null() };
    if let Some(call) = host.call { call(host.instance, method, &request, discard_v2, 1); }
}
