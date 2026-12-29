import { readFile, writeFile } from "node:fs/promises"
import { render } from "takumi-js"
import { wordmark } from "../../assets/brand.ts"
import { machine } from "../src/machine.ts"
import { site } from "../src/site.ts"

const address = (site.url || site.repo).replace(/^https?:\/\//, "")
const html = `<style>
  .card {
    --accent: #7842c5;
    --paper: #faf9f6;
    width: 100%;
    height: 100%;
    padding: 60px;
    background: var(--paper);
    color: #201d27;
    font: 27px "IBM Plex Mono";
  }
  .brand svg { width: 100px }
  .title { margin: 114px 0 150px; font: 100px/.9 VT323 }
  span { color: var(--accent) }
  .cursor { display: inline-block; width: .36em; height: .65em; margin-left: .09em; vertical-align: -.045em; background: var(--accent) }
  .machine { position: absolute; right: 26px; top: 82px; width: 580px }
</style>
<div class="card">
  <div class="brand">${wordmark}</div>
  <div class="title"><span>Headless</span><br>Agent<span class="cursor"></span></div>
  <div>${address}</div>
  ${machine}
</div>`

const png = await render(html, {
  width: 1200,
  height: 630,
  fonts: [
    await readFile(new URL(import.meta.resolve("@fontsource/vt323/files/vt323-latin-400-normal.woff2"))),
    await readFile(new URL(import.meta.resolve("@fontsource/ibm-plex-mono/files/ibm-plex-mono-latin-400-normal.woff2"))),
  ],
})

await writeFile(new URL("../public/og.png", import.meta.url), png)
console.log("Rendered public/og.png")
