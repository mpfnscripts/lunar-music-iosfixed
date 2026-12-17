module lunarmusic

go 1.21

require github.com/jchv/go-webview2 v0.0.0

require golang.org/x/sys v0.30.0 // indirect

replace github.com/jchv/go-webview2 => ./third_party/go-webview2

replace golang.org/x/sys => ./third_party/sys
