pub(crate) fn inject_thinking(body: &[u8], mode: &str, budget: i64, level: &str) -> String {
    let body_text = String::from_utf8_lossy(body);
    let trimmed = body_text.trim();
    let thinking = format!(
        r#""plugin_example_thinking":{{"mode":"{}","budget":{},"level":"{}"}}"#,
        json_escape(mode),
        budget,
        json_escape(level),
    );
    if trimmed.starts_with('{') && trimmed.ends_with('}') {
        let inner = &trimmed[1..trimmed.len() - 1];
        if inner.trim().is_empty() {
            format!("{{{}}}", thinking)
        } else {
            format!("{{{},{} }}", inner, thinking)
        }
    } else {
        format!(
            r#"{{"original_body":"{}","plugin_example_thinking":{{"mode":"{}","budget":{},"level":"{}"}}}}"#,
            json_escape(&body_text),
            json_escape(mode),
            budget,
            json_escape(level),
        )
    }
}

pub(crate) fn json_escape(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for ch in value.chars() {
        match ch {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            ch if ch.is_control() => out.push(' '),
            ch => out.push(ch),
        }
    }
    out
}
