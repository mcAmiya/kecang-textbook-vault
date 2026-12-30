// Package catalogtrust embeds the only Ed25519 public keys 课藏 accepts as
// signers of a 课迹 catalogue. Updating this file requires a new binary release;
// a network response can never add or replace a trusted key.
package catalogtrust

import _ "embed"

//go:embed keys.json
var KeysJSON []byte
