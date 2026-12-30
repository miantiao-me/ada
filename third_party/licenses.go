// Package thirdparty embeds the license texts distributed with the Ada CLI.
package thirdparty

import _ "embed"

var (
	//go:embed GO_NOTICES
	GoNotices string

	//go:embed moejs/LICENSE
	ApacheLicense string

	//go:embed moejs/THIRD_PARTY_NOTICES
	MoeJSNotices string

	//go:embed UPSTREAM_LICENSE
	UpstreamLicense string

	//go:embed esbuild/LICENSE
	EsbuildLicense string
)
