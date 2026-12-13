# internal/mls testdata

- `*.json.gz`: the IETF interop test vectors from github.com/mlswg/mls-implementations, as the upstream library
  (github.com/emersion/go-mls, commit 08bd20b5) carried them, cut to cipher suites 1 and 3 and to the first 20
  `messages` cases. They are public test values; they are gzipped because their fields named `secret` and `key` read
  as secrets to the secret scan.
- `openmls-agent.json`: B68.76's vectors from the phone's own MLS crate (talyvor-mobile `native/mls`, OpenMLS 0.9.2).
  Remade with `B6876_RECORD=1 go test -run TestB6876 ./internal/mls/` (needs cargo); `openmls-agent/` is the tool.
