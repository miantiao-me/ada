export const sourceInstallBase = "https://ada.agi.li"
const configuredURL = process.env.ADA_SITE_URL?.trim() ?? sourceInstallBase
const origin = configuredURL ? new URL(configuredURL) : undefined
if (origin && origin.protocol !== "https:" && origin.protocol !== "http:") {
  throw new Error("ADA_SITE_URL must be an HTTP or HTTPS origin")
}
const url = origin?.origin ?? ""
const version = process.env.ADA_VERSION?.trim() || "dev"

export const site = {
  name: "Ada",
  title: "Ada — Headless Agent",
  description: "Run Ada in your terminal, editor or CI to compare documents, edit code and run tests with the model and permissions you choose.",
  url,
  installBase: url || sourceInstallBase,
  // Social preview, 1200×630. Source: og/og.html; regenerate with `npm run og`.
  image: url ? `${url}/og.png` : "",
  repo: "https://github.com/miantiao-me/ada",
  version: /^[0-9]/.test(version) ? `v${version}` : version,
}
