// Package releasesnapshot embeds the signed catalogue downloaded and verified
// by the release workflow. The committed placeholder carries no catalogue, so
// source builds have no embedded metadata; release builds replace it with a
// real signed bundle immediately before compiling.
package releasesnapshot

import _ "embed"

//go:embed catalog.bundle.json
var CatalogBundle []byte
