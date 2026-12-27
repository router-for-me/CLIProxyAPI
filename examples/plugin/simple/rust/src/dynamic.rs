use crate::business::{inject_thinking, json_escape};
use cliproxy_abi_v2::{
    contract::{value::Kind, Message, Record},
    segment,
};
use prost::Message as _;
use std::sync::atomic::{AtomicI64, Ordering};

fn field<'a>(r: Option<&'a Record>, key: &str) -> Option<&'a Kind> {
    r?.fields
        .iter()
        .find(|x| x.name == key)?
        .value
        .kind
        .as_ref()
}
fn text<'a>(r: Option<&'a Record>, name: &str, fallback: &'a str) -> &'a str {
    if let Some(Kind::Text(s)) = field(r, name) {
        s
    } else {
        fallback
    }
}
fn fill(r: &mut Record, n: usize) {
    static COUNT: AtomicI64 = AtomicI64::new(0);
    for x in &mut r.fields {
        match &mut x.value.kind {
            Some(Kind::Object(child)) => fill(child, n),
            Some(Kind::Segment(s)) => s.length = n as u64,
            Some(Kind::Integer(i)) if x.name == "Count" => {
                *i = COUNT.fetch_add(1, Ordering::SeqCst) + 1
            }
            _ => (),
        }
    }
}
unsafe fn dynamic_reply(
    method: u32,
    input: &Frame,
    reply: Reply,
    ticket: u64,
    template: &[u8],
) -> i32 {
    if input.metadata.len > isize::MAX as u64
        || (input.metadata.len != 0 && input.metadata.ptr.is_null())
    {
        return 1;
    }
    let bytes = if input.metadata.len == 0 {
        &[][..]
    } else {
        std::slice::from_raw_parts(input.metadata.ptr, input.metadata.len as usize)
    };
    let (Ok(req), Ok(mut out)) = (Message::decode(bytes), Message::decode(template)) else {
        return 1;
    };
    let r = req.fields.as_ref();
    let key = match method {
        9 => "RawJSON",
        12 => "StorageJSON",
        26 => "Payload",
        _ => "Body",
    };
    let raw = match field(r, key) {
        Some(Kind::Segment(s)) => match segment(input, s) {
            Some(bytes) => bytes,
            None => return 1,
        },
        _ => &[],
    };
    if out.reuse_body == Some(true) {
        if matches!(field(r, key), Some(Kind::Segment(_))) {
            return send(reply, ticket, 2, template, &[]);
        }
        let failure = cliproxy_abi_v2::contract::Failure {
            code: "invalid_request".into(),
            message: "request body field is required".into(),
            ..Default::default()
        };
        return send(reply, ticket, 3, &failure.encode_to_vec(), &[]);
    }
    let body = match method {
        24 => format!(
            r#"{{"id":"plugin-example-rust","object":"chat.completion","model":"{}","format":"{}"}}"#,
            json_escape(text(r, "Model", "plugin-example-rust-model")),
            json_escape(text(r, "Format", "chat-completions"))
        ),
        26 => format!(r#"{{"total_tokens":{}}}"#, raw.len().div_ceil(4)),
        27 | 50 => format!(
            r#"{{"plugin":"example-rust","method":"{}","target":"{}"}}"#,
            json_escape(text(r, "Method", "GET")),
            json_escape(text(
                r,
                "URL",
                text(r, "Path", "/v0/resource/plugins/example-rust/status")
            ))
        ),
        45 => {
            let config = match field(r, "Config") {
                Some(Kind::Object(c)) => Some(c),
                _ => None,
            };
            let budget = match field(config, "Budget") {
                Some(Kind::Integer(b)) => *b,
                _ => 0,
            };
            inject_thinking(
                raw,
                text(config, "Mode", ""),
                budget,
                text(config, "Level", ""),
            )
        }
        _ => String::new(),
    };
    let payload = if matches!(method, 9 | 12) {
        raw
    } else {
        body.as_bytes()
    };
    if let Some(fields) = out.fields.as_mut() {
        fill(fields, payload.len());
    }
    if method == 46 {
        return send(reply, ticket, 2, &out.encode_to_vec(), &[]);
    }
    send(reply, ticket, 2, &out.encode_to_vec(), &[payload.into()])
}
