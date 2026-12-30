package cli

import "github.com/miantiao-me/ada/third_party"

func licenseText() string {
	return "MIT\nApache-2.0\nUnicode-3.0\nICU\nBSD-3-Clause\nBSD-2-Clause\nOFL-1.1\nBSD-1-Clause\nSunPro\n\n" +
		thirdparty.GoNotices + thirdparty.ApacheLicense + "\n" + thirdparty.MoeJSNotices +
		"\nAda upstream\n\n" + thirdparty.UpstreamLicense +
		"\nesbuild\n\n" + thirdparty.EsbuildLicense
}
