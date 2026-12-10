module gofastsh

go 1.26.8

require (
	golang.org/x/net v0.64.0
	golang.org/x/sys v0.51.0
	golang.org/x/text v0.44.0
	mvdan.cc/sh/v3 v3.15.0
)

require golang.org/x/term v0.48.0 // indirect

replace mvdan.cc/sh/v3 => ./third_party/mvdan-sh
