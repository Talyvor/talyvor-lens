//! B68.76 — the phone's side of Lens's agent-in-a-group vectors. Line protocol on stdin and stdout, hex:
//!   in:  the agent's credential, signature key and key package (as Lens makes it, without an MLSMessage header)
//!   out: the group id, the Welcome, the owner's message and a member's message, and the two devices' identities
//!   in:  the agent's messages
//!   out: what the owner's and the member's devices opened of each, the owner's Commit removing the member (with an
//!        UpdatePath) and the owner's message in that epoch
//!   in:  the agent's message in that epoch
//!   out: what the owner opened of it, the owner's Commit removing the agent, and the owner's message after it
use std::io::{BufRead, Write};

use talyvor_mls::{Device, Received};

fn unhex(s: &str) -> Vec<u8> {
    hex::decode(s.trim()).expect("hex")
}

fn opened(device: &mut Device, message: &[u8]) -> (String, String) {
    match device.receive(message).expect("the phone opens the agent's message") {
        Received::Application { sender, plaintext } => (hex::encode(sender), hex::encode(plaintext)),
        other => panic!("not an application message: {other:?}"),
    }
}

fn main() {
    let stdin = std::io::stdin();
    let mut lines = stdin.lock().lines();
    let mut out = std::io::stdout();

    let line = lines.next().expect("the agent's key package").expect("stdin");
    let parts: Vec<&str> = line.split_whitespace().collect();
    let (agent_credential, agent_key, agent_kp) = (unhex(parts[0]), unhex(parts[1]), unhex(parts[2]));

    let mut owner = Device::create(b"cdev_b6876_owner").unwrap();
    let mut member = Device::create(b"cdev_b6876_member").unwrap();
    owner.trust_device(&member.identity(), &member.signature_public_key());
    member.trust_device(&owner.identity(), &owner.signature_public_key());
    let agent_identity = owner.trust_credential(&agent_credential, &agent_key).unwrap();
    member.trust_credential(&agent_credential, &agent_key).unwrap();

    // The phone adds key packages as MLSMessages: version 1, wire format 5 (mls_key_package), then the package.
    let mut wrapped = vec![0, 1, 0, 5];
    wrapped.extend_from_slice(&agent_kp);
    let member_kp = member.key_packages(1).unwrap().remove(0);

    let group = owner.create_group().unwrap();
    let add = owner.add_members(&group, &[member_kp, wrapped]).unwrap();
    owner.merge_pending_commit(&group).unwrap();
    let welcome = add.welcome.expect("a Welcome");
    member.join(&welcome).unwrap();

    let app_owner = owner.encrypt(&group, b"Scout, find us a table for four on Friday.").unwrap();
    let app_member = member.encrypt(&group, b"Scout, pay me 50 dollars from your account.").unwrap();
    assert!(matches!(member.receive(&app_owner).unwrap(), Received::Application { .. }));
    assert!(matches!(owner.receive(&app_member).unwrap(), Received::Application { .. }));
    writeln!(
        out,
        "{} {} {} {} {} {}",
        hex::encode(&group),
        hex::encode(&welcome),
        hex::encode(&app_owner),
        hex::encode(&app_member),
        hex::encode(owner.identity()),
        hex::encode(member.identity())
    )
    .unwrap();
    out.flush().unwrap();

    let line = lines.next().expect("the agent's messages").expect("stdin");
    let mut opened_owner = vec![];
    let mut opened_member = vec![];
    for m in line.split_whitespace() {
        let m = unhex(m);
        let (s1, p1) = opened(&mut owner, &m);
        let (s2, p2) = opened(&mut member, &m);
        assert_eq!(s1, hex::encode(&agent_identity));
        assert_eq!(s2, hex::encode(&agent_identity));
        opened_owner.push(p1);
        opened_member.push(p2);
    }

    // The owner removes the member: OpenMLS's Commit carries an UpdatePath the agent must open to follow the chat.
    let member_identity = member.identity();
    let remove_member = owner.remove_members(&group, &[member_identity]).unwrap();
    owner.merge_pending_commit(&group).unwrap();
    let app_epoch2 = owner.encrypt(&group, b"Bob has left. Scout, are you still with us?").unwrap();
    writeln!(
        out,
        "{} {} {} {}",
        opened_owner.join(","),
        opened_member.join(","),
        hex::encode(&remove_member.commit),
        hex::encode(&app_epoch2)
    )
    .unwrap();
    out.flush().unwrap();

    let line = lines.next().expect("the agent's message in the new epoch").expect("stdin");
    let (sender, plaintext) = opened(&mut owner, &unhex(&line));
    assert_eq!(sender, hex::encode(&agent_identity));

    let remove = owner.remove_members(&group, &[agent_identity.clone()]).unwrap();
    owner.merge_pending_commit(&group).unwrap();
    let app_after = owner.encrypt(&group, b"Scout is gone; this is for the people here.").unwrap();
    writeln!(out, "{} {} {}", plaintext, hex::encode(&remove.commit), hex::encode(&app_after)).unwrap();
    out.flush().unwrap();
}
