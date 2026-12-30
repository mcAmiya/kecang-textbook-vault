// Command verify-catalog checks a downloaded 课迹 signed catalogue bundle
// against the public keys compiled into 课藏. The release workflow runs it
// before injecting the bundle as an embedded first-run/offline snapshot.
package main

import (
	"flag"
	"fmt"
	"os"

	"textbook-sync/local-app/internal/localapp"
)

func main() {
	bundlePath := flag.String("bundle", "", "课迹签名包 catalog.bundle.json 的路径")
	flag.Parse()
	if *bundlePath == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "用法：verify-catalog -bundle <catalog.bundle.json>")
		os.Exit(2)
	}
	raw, err := os.ReadFile(*bundlePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取签名包失败：%v\n", err)
		os.Exit(1)
	}
	verified, err := localapp.VerifyCatalogBundle(raw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "课迹目录签名校验失败：%v\n", err)
		os.Exit(1)
	}
	fmt.Printf("课迹目录签名有效：key_id=%s published_at=%s generated_at=%s catalog_sha256=%s catalog_size=%d bundle_sha256=%s\n",
		verified.KeyID, verified.PublishedAtRaw, verified.CatalogGeneratedAt, verified.CatalogSHA256, len(verified.CatalogBytes), verified.BundleSHA256)
}
