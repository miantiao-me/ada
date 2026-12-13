const configuredURL = process.env.ADA_SITE_URL?.trim()
const origin = configuredURL ? new URL(configuredURL) : undefined
if (origin && origin.protocol !== "https:" && origin.protocol !== "http:") {
  throw new Error("ADA_SITE_URL must be an HTTP or HTTPS origin")
}
const url = origin?.origin ?? ""
const binaryBytes = Number(process.env.ADA_BINARY_BYTES)
const binarySize = Number.isSafeInteger(binaryBytes) && binaryBytes > 0
  ? `${(binaryBytes / 1024 ** 2).toFixed(1)} MiB`
  : ""
const version = process.env.ADA_VERSION?.trim() || "dev"

export const sourceInstallBase = "https://raw.githubusercontent.com/miantiao-me/ada/main/website/public"

export const site = {
  name: "Ada",
  title: "Ada — Headless coding agent",
  description: "Run Ada from your ADE, shell, or CI pipeline. Connect over ACP, pipe in a prompt, or stream JSON events from a single binary.",
  url,
  installBase: url || sourceInstallBase,
  // Social preview, 1200×630. Source: og/og.html; regenerate with `npm run og`.
  image: url ? `${url}/og.png` : "",
  repo: "https://github.com/miantiao-me/ada",
  version: /^[0-9]/.test(version) ? `v${version}` : version,
  binarySize,
}
