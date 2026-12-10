module example.com/app

go 1.22

require github.com/spf13/cobra v1.8.0 // direct

require (
	github.com/stretchr/testify v1.9.0
	golang.org/x/sync v0.7.0 // indirect
)

replace example.com/x => ../x
