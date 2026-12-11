# Vendored dependencies

Run `GOFLAGS=-mod=mod go mod tidy` after changing module requirements or imports,
then run `make vendor` from the repository root. The target regenerates `vendor/`
from `go.mod` and `go.sum`, then applies the files listed in `patches/series` in
order. The empty series ships the upstream modules as published.

If a vendored patch is needed, add it to this directory and list its filename
in `series`, one filename per line. Regenerate vendor with the same target.
