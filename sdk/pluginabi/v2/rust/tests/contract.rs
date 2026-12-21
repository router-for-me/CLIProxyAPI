use cliproxy_abi_v2::contract::Message;
use prost::Message as _;
#[test]
fn preserve_update_flags() {
    let value = Message::decode(&[16u8,1][..]).unwrap();
    assert_eq!(value.reuse_body, Some(true));
    assert_eq!(value.encode_to_vec(), [16,1]);
}
