module github.com/solomonsealed/geotiff-go/examples/worker

go 1.26

require (
	github.com/solomonsealed/geotiff-go v0.0.0
	github.com/solomonsealed/icechunk-go v0.1.0
	github.com/solomonsealed/zarr-go v0.2.1-0.20261217072940-38435b539a95
)

require (
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/ulikunitz/xz v0.5.18 // indirect
)

replace github.com/solomonsealed/geotiff-go => ../..
