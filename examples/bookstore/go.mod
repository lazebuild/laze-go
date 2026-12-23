module laze.build/laze/examples/bookstore

go 1.27

require (
	github.com/tetratelabs/wazero v1.12.0
	laze.build/laze v0.1.0
)

require golang.org/x/sys v0.44.0 // indirect

replace laze.build/laze => ../..
