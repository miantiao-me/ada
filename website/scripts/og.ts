import { writeFile } from "node:fs/promises"
import puppeteer from "puppeteer-core"
import { chrome } from "./chrome.ts"
import { wordmark } from "../../assets/brand.ts"
import { machine } from "../src/machine.ts"
import { site } from "../src/site.ts"

if (!chrome) {
  if (site.url || !process.argv.includes("--for-build")) {
    throw new Error("Install Chrome or Chromium, or set CHROME_BIN to its executable.")
  }
  // A local build doesn't advertise a share image without a public origin.
  console.log("Share image skipped for this local build.")
  process.exit(0)
}

const source = new URL("../og/og.html", import.meta.url)
const output = new URL("../public/og.png", import.meta.url)
const browser = await puppeteer.launch({
  executablePath: chrome,
  pipe: true,
  defaultViewport: { width: 1200, height: 630, deviceScaleFactor: 1 },
})
try {
  const page = await browser.newPage()
  await page.goto(source.href)
  const address = (site.url || site.repo).replace(/^https?:\/\//, "")
  await page.$eval(".url", (node, value) => { node.textContent = value }, address)
  await page.evaluate(async (brand, art) => {
    document.querySelector(".brand")!.innerHTML = brand
    document.body.insertAdjacentHTML("beforeend", art)
    await document.fonts.ready
  }, wordmark, machine)
  await writeFile(output, await page.screenshot({ type: "png" }))
  console.log("Rendered public/og.png")
} finally {
  await browser.close()
}
