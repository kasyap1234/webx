
## Working in this repo
1. Before you use a library, API, CLI flag or config option whose current behavior you aren't sure of, check its current documentation on the web: this repo runs on Go 1.27 and Astro 7, which can be newer than your training data. Changes that only touch this repository's own code don't need a search.
2. Match the structure and style of the surrounding package, and keep packages focused. Optimize where profiling or the `bench/` suite shows a real cost, not speculatively. Before finishing a Go change, run `go test ./...`, `go vet ./...` and `gofmt -l .` (must print nothing), as CONTRIBUTING.md describes.
