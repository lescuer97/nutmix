# Core Lightning gRPC bindings

The schemas come from [`cln-grpc/proto` in Core Lightning v26.06.10](https://github.com/ElementsProject/lightning/tree/e8b1609e67575036bd80aec32605e830f8f651cc/cln-grpc/proto). Nutmix prefixes both filenames with `cln_`, adjusts the primitives import accordingly, and adds its existing `go_package` option. The RPC and message definitions are upstream's.

The Nutmix CLN backend targets v26.06.10. It needs the `xpay` and `askrene` plugins. If the gRPC rune restricts methods, allow `getinfo`, `getroutes`, `xpay`, `listpays`, `invoice`, `listinvoices`, and `listfunds`. The quote path uses the per-hop `amount_in_msat` introduced in v26.06; it does not fall back to `getroute` or `pay` on older nodes. Route searches allow fees up to the greater of 5 sat or 10% of the principal; actual payment fees remain capped by the quote’s reserve.

To refresh the schemas, run from `internal/lightning/proto` (requires `curl` and GNU `sed`):

```sh
set -eu
base=https://raw.githubusercontent.com/ElementsProject/lightning/e8b1609e67575036bd80aec32605e830f8f651cc/cln-grpc/proto
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
for name in node primitives; do
  curl -fsSLo "$tmp/$name.proto" "$base/$name.proto"
  sed -e '/^package cln;/a option go_package = "./cln_grpc";' \
      -e 's/^import "primitives\.proto";/import "cln_primitives.proto";/' \
      "$tmp/$name.proto" > "cln_$name.proto"
done
```

To regenerate the three Go files from the checked-in schemas, use `protoc` 36.1 and the following plugins on `PATH`. The Go message generator is pinned for reproducible output. Versioned `go install` commands do not update this module's dependencies.

```sh
go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.30.0
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.0
protoc --go_out=paths=source_relative:. --go-grpc_out=paths=source_relative:. \
  cln_node.proto cln_primitives.proto
```
