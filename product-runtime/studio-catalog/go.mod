module github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog

go 1.26.12

require (
	github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope v0.0.0
	github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings v0.0.0
)

replace github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope => ../context-envelope

replace github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings => ../platform-settings
