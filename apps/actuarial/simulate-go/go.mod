module github.com/sajonaro/distr-comp-eng/apps/actuarial/simulate-go

go 1.26.0

// The SDK lives in this repo; the image is built from the repo root so it can see it.
replace github.com/sajonaro/distr-comp-eng/sdk/go => ../../../sdk/go

require (
	github.com/apache/arrow-go/v18 v18.9.0
	github.com/sajonaro/distr-comp-eng/sdk/go v0.0.0-00010101000000-000000000000
	gonum.org/v1/gonum v0.17.0
)

require (
	github.com/goccy/go-json v0.12.0 // indirect
	github.com/google/flatbuffers v25.12.19+incompatible // indirect
	github.com/klauspost/compress v1.20.3 // indirect
	github.com/klauspost/cpuid/v2 v2.4.2 // indirect
	github.com/pierrec/lz4/v4 v4.1.33 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	golang.org/x/exp v0.0.0-20260112195511-716be5621a96 // indirect
	golang.org/x/sys v0.49.0 // indirect
)
