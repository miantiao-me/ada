import assert from "node:assert/strict"
import { readdir, readFile } from "node:fs/promises"
import puppeteer from "puppeteer-core"
import { preview } from "vite"
import { chrome } from "./chrome.ts"

declare global {
  interface Window { layoutShift: number; copied?: string }
}

assert.ok(chrome, "Install Chrome or set CHROME_BIN")
const server = await preview({
  configFile: false,
  appType: "mpa",
  build: { outDir: "dist/client" },
  preview: { host: "127.0.0.1", port: 0 },
})
try {
  await using browser = await puppeteer.launch({ executablePath: chrome, pipe: true })
  const page = await browser.newPage()
  await page.setCacheEnabled(false)
  page.setDefaultTimeout(5000)
  const origin = server.resolvedUrls!.local[0]
  const chapters = (await readdir("../docs")).filter(file => file.endsWith(".md") && file !== "development.md")
  const guideIndex = await readFile("dist/client/llms.txt", "utf8")
  const full = await readFile("dist/client/llms-full.txt", "utf8")
  assert.ok(!guideIndex.includes("development.md"))
  assert.ok(full.includes("https://github.com/miantiao-me/ada/blob/master/docs/development.md#build"))
  for (const file of chapters) {
    assert.ok(guideIndex.includes("/docs/" + file))
    assert.ok(full.includes(await readFile("dist/client/docs/" + file, "utf8")))
  }
  await page.evaluateOnNewDocument(() => {
    window.layoutShift = 0
    new PerformanceObserver(list => {
      for (const entry of list.getEntries()) {
        const shift = entry as PerformanceEntry & { hadRecentInput: boolean, value: number }
        if (!shift.hadRecentInput) window.layoutShift += shift.value
      }
    }).observe({ type: "layout-shift", buffered: true })
  })
  let maxShift = 0
  for (const width of [1366, 768, 390]) {
    // Delay scripts and fonts at the tablet breakpoint so the first paint is observable.
    await page.emulateNetworkConditions(width === 768
      ? { download: 1_000_000, upload: 250_000, latency: 150 }
      : null)
    await page.setViewport({ width, height: 844 })
    for (const path of [...chapters.map(file => "docs/" + file.slice(0, -3)), "404.html", ""]) {
      await page.goto(origin + path)
      if (!path) await page.waitForSelector(".copy:enabled")
      else if (path.startsWith("docs/")) await page.waitForSelector(".contents-toggle:enabled")
      const score = await page.evaluate(async () => {
        await document.fonts.ready
        await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))
        const bounds = (selector: string) => document.querySelector(selector)?.getClientRects()[0]
        const heading = bounds("h1")!
        const left = bounds("#nd-sidebar a") ?? heading
        const right = bounds("#nd-toc a") ?? bounds(".hero") ?? heading
        const footer = bounds(".halftone")
        const aligned = Math.abs(left.left - bounds(".brand")!.left) < 1
          && Math.abs(right.right - bounds(".bar nav")!.right) < 1
          && (!footer || (Math.abs(footer.left - left.left) < 1 && Math.abs(footer.right - right.right) < 1))
        return { shift: window.layoutShift, width: document.documentElement.scrollWidth, aligned }
      })
      maxShift = Math.max(maxShift, score.shift)
      assert.ok(score.shift < 0.01, `${path || "/"} at ${width}px shifted by ${score.shift}`)
      assert.ok(score.width <= width, `${path || "/"} overflows at ${width}px`)
      assert.ok(score.aligned, `${path || "/"} has inconsistent margins at ${width}px`)
    }
  }
  console.log(`Checked ${chapters.length + 2} pages at 1366, 768 (throttled) and 390 px. Maximum layout shift ${maxShift}`)
  const themeColor = () => page.$$eval('meta[name="theme-color"]', tags =>
    tags.filter(tag => matchMedia(tag.media).matches).map(tag => tag.content))
  const dark = async () => {
    await page.emulateMediaFeatures([{ name: "prefers-color-scheme", value: "dark" }])
    assert.equal(await page.evaluate(() => getComputedStyle(document.documentElement).backgroundColor), "rgb(23, 21, 27)")
    assert.deepEqual(await themeColor(), ["#17151b"])
    await page.emulateMediaFeatures([{ name: "prefers-color-scheme", value: "light" }])
    assert.equal(await page.evaluate(() => getComputedStyle(document.documentElement).backgroundColor), "rgb(250, 249, 246)")
    assert.deepEqual(await themeColor(), ["#faf9f6"])
    await page.emulateMediaFeatures()
  }
  await dark()
  const install = () => page.$$eval(".install .snippet", nodes => nodes
    .filter(node => node.getClientRects().length)
    .map(node => node.querySelector("code")!.textContent).join("\n"))
  const curl = /^curl -fsSL https?:\/\/\S+\/install\.sh \| sh$/
  const first = await install()
  assert.match(first, curl)
  await page.focus(".install input:checked")
  await page.keyboard.press("ArrowRight")
  assert.match(await install(), /^irm https?:\/\/\S+\/install\.ps1 \| iex$/)
  await page.keyboard.press("ArrowRight")
  assert.match(await install(), /^npm install -g ada(@next)?$/)
  await page.keyboard.press("ArrowRight")
  const brew = await install()
  assert.match(brew, /^brew tap miantiao-me\/ada https:\/\/github\.com\/miantiao-me\/ada &&\nbrew install (--HEAD )?miantiao-me\/ada\/ada$/)
  await page.setViewport({ width: 320, height: 760 })
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth))
  // Exercise the copy controls without overwriting the developer's clipboard.
  await page.evaluate(() => {
    navigator.clipboard.writeText = async text => { window.copied = text }
  })
  await page.emulateMediaFeatures([{ name: "prefers-color-scheme", value: "dark" }])
  await page.click('button[aria-label="Copy Homebrew install command"]')
  assert.equal(await page.evaluate(() => window.copied), brew)
  await page.waitForSelector('.install [role="status"]:not(:empty)')
  const contrast = await page.evaluate(() => {
    const luminance = (rgb: string) => {
      const [r, g, b] = rgb.match(/\d+/g)!.map(n => Number(n) / 255)
        .map(c => c <= .04045 ? c / 12.92 : ((c + .055) / 1.055) ** 2.4)
      return .2126 * r + .7152 * g + .0722 * b
    }
    return ['.install label:has(:checked)', '.install [role="status"]:not(:empty)'].map(selector => {
      const style = getComputedStyle(document.querySelector(selector)!)
      const fg = luminance(style.color)
      const bg = luminance(style.backgroundColor)
      return (Math.max(fg, bg) + .05) / (Math.min(fg, bg) + .05)
    })
  })
  assert.ok(contrast.every(value => value >= 4.5), 'Low install control contrast ' + contrast)
  await page.emulateMediaFeatures()
  await page.setViewport({ width: 390, height: 844 })
  await page.focus(".install input:checked")
  await page.keyboard.press("ArrowRight")
  assert.match(await install(), /^mise use -g (github:miantiao-me\/ada@latest|'github:miantiao-me\/ada\[prerelease=true\]@[\w.-]+')$/)
  await page.keyboard.press("ArrowRight")
  assert.equal(await install(), first)
  const marks = await page.evaluate(async () => {
    const logo = document.querySelector(".brand svg")!.outerHTML
    const icon = document.querySelector<HTMLLinkElement>('link[rel="icon"]')!.href
    async function check(src: string, width: number, height: number, cx: number, cy: number) {
      const image = new Image()
      image.src = src
      await image.decode()
      const canvas = document.createElement("canvas")
      canvas.width = width * 4
      canvas.height = height * 4
      const ctx = canvas.getContext("2d")!
      ctx.drawImage(image, 0, 0, canvas.width, canvas.height)
      const pixel = (x: number, y: number) => ctx.getImageData((cx + x) * 4, (cy + y) * 4, 1, 1).data
      // The straight stem covers the ring from top to bottom, tangent to the clear counter.
      const purple = (x: number, y: number) => {
        const [r, , b, a] = pixel(x, y)
        return a === 255 && b > r
      }
      return [-19, -12, 0, 12, 19].every(y => purple(9, y) && purple(18, y))
        && pixel(8, 0)[3] === 0 && pixel(20, 0)[3] === 0
    }
    return Promise.all([
      check("data:image/svg+xml," + encodeURIComponent(logo), 132, 54, 113, 34),
      check(icon, 48, 48, 24, 24),
    ])
  })
  assert.deepEqual(marks, [true, true], "The a needs a straight purple stem and a clear counter")
  await page.evaluate(() => {
    navigator.clipboard.writeText = async () => { throw new Error("Permission denied") }
  })
  await page.click('button[aria-label="Copy Shell install command"]')
  assert.equal(await page.evaluate(() => window.getSelection()?.toString()), first)

  await page.emulateMediaFeatures([{ name: "prefers-reduced-motion", value: "no-preference" }])
  await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight))
  assert.doesNotMatch(await page.$eval("footer", el => el.textContent), /Linux x64|MiB/)
  const logo = await page.waitForSelector("footer canvas", { visible: true })
  assert.ok(logo)
  const print = await logo.evaluate(el => (el as HTMLCanvasElement).toDataURL())
  await logo.click({ offset: { x: 70, y: 60 } })
  await page.waitForFunction((canvas, initial) => (canvas as HTMLCanvasElement).toDataURL() !== initial, {}, logo, print)
  const height = await page.evaluate(() => document.body.scrollHeight)
  await page.emulateMediaFeatures([{ name: "prefers-reduced-motion", value: "reduce" }])
  await page.waitForSelector("footer svg", { visible: true })
  assert.equal(await page.evaluate(() => document.body.scrollHeight), height)
  await page.click('footer a[href="#top"]')
  await page.waitForFunction(() => window.scrollY === 0)
  await page.emulateMediaFeatures()

  await page.click('.example a[href="/docs/integrations#ci"]')
  await page.waitForSelector("article #ci")
  await dark()
  assert.equal(new URL(page.url()).hash, "#ci")
  await page.click('nav a[href="/docs/getting-started"]')
  await page.waitForSelector("article #first-run")
  assert.equal(await page.$eval("article pre code", el => el.textContent.trim()), first)
  assert.ok(await page.$eval("article", el => el.clientWidth >= innerWidth * 0.9))
  await page.click("button[aria-label=Contents]")
  await page.waitForSelector('aside a[href="/docs/integrations"]', { visible: true })

  // Every public article must also work on a direct visit without JavaScript.
  await page.setJavaScriptEnabled(false)
  await page.goto(origin + "404.html")
  await page.click('main a[href="/"]')
  await page.waitForSelector(".install")
  assert.match(await install(), curl)
  await page.click('.install label:has([value="Homebrew"])')
  assert.equal(await install(), brew)
  for (const file of chapters) {
    const title = (await readFile("../docs/" + file, "utf8")).split("\n")[0].slice(2).trim()
    const response = await page.goto(origin + "docs/" + file.slice(0, -3))
    assert.equal(response?.status(), 200, file)
    assert.equal(await page.title(), title + " · Ada", file)
    assert.deepEqual(await page.$$eval("h1", nodes => nodes.map(n => n.textContent)), [title], file)
  }
} finally {
  await server.close()
}
