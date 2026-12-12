module rag.local/client

go 1.23.0

toolchain go1.27.5

require (
	github.com/BurntSushi/toml v1.6.0
	github.com/mattn/go-sqlite3 v1.14.53
	github.com/spf13/cobra v1.10.2
	github.com/spf13/pflag v1.0.9
	rag.local/nas v0.0.0
)

require github.com/inconshreveable/mousetrap v1.1.0 // indirect

replace rag.local/nas => ../nas_server
