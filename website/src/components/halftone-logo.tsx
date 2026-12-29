import { useEffect, useRef } from "react"
import { wordmark } from "../../../assets/brand.ts"

// Adapted from AsciiUI's HalftoneLogo (MIT, /asciiui-license.txt).
// https://github.com/MdKasif0/AsciiUI/blob/main/src/components/HalftoneLogo.tsx
type Dot = {
  homeX: number; homeY: number; radius: number; accent: boolean
  x: number; y: number; vx: number; vy: number
}

function sample(image: HTMLImageElement, width: number, height: number) {
  const gap = Math.max(3.5, width / 176)
  const cols = Math.ceil(width / gap)
  const rows = Math.ceil(height / gap)
  // Sample nine points per cell so dots along curved edges shrink with coverage.
  const sheet = document.createElement("canvas")
  sheet.width = cols * 3
  sheet.height = rows * 3
  const context = sheet.getContext("2d")!
  context.drawImage(image, 0, 0, width * 3 / gap, width * 3 / gap * 54 / 132)
  const pixels = context.getImageData(0, 0, sheet.width, sheet.height).data
  const dots: Dot[] = []
  for (let row = 0; row < rows; row++) {
    for (let col = 0; col < cols; col++) {
      let coverage = 0, purple = 0
      for (let y = 0; y < 3; y++) {
        for (let x = 0; x < 3; x++) {
          const i = ((row * 3 + y) * sheet.width + col * 3 + x) * 4
          const alpha = pixels[i + 3] / 255
          coverage += alpha
          if (pixels[i + 2] > pixels[i]) purple += alpha
        }
      }
      if (coverage < .5) continue
      const x = (col + .5) * gap, y = (row + .5) * gap
      dots.push({
        homeX: x, homeY: y, x, y, vx: 0, vy: 0,
        radius: Math.sqrt(coverage / 9) * gap * .52,
        accent: purple > coverage / 2,
      })
    }
  }
  return dots
}

export function HalftoneLogo() {
  const ref = useRef<HTMLCanvasElement>(null)

  useEffect(() => {
    const canvas = ref.current!
    const box = canvas.parentElement!
    const ctx = canvas.getContext("2d")
    if (!ctx) return
    const scheme = matchMedia("(prefers-color-scheme: dark)")
    let ink: string, accent: string, colors: string[]
    const motion = matchMedia("(prefers-reduced-motion: no-preference)")
    const image = new Image()
    let dots: Dot[] = []
    let frame = 0, visible = false
    let pointer: { x: number; y: number } | undefined
    let ring: { x: number; y: number; start: number } | undefined

    const draw = (now: number) => {
      frame = 0
      const radius = Math.min(84, canvas.clientWidth / 8)
      const age = ring ? now - ring.start : 0
      if (age >= 900) ring = undefined
      let moving = false
      ctx.clearRect(0, 0, canvas.width, canvas.height)
      for (const dot of dots) {
        if (ring) {
          const dx = dot.homeX - ring.x, dy = dot.homeY - ring.y
          const d = Math.hypot(dx, dy) || 1
          const band = 1 - Math.abs(d - age * .9) / 26
          if (band > 0) {
            const force = band * 3.2 * (1 - age / 900) / d
            dot.vx += dx * force
            dot.vy += dy * force
          }
        }
        if (pointer) {
          const dx = dot.x - pointer.x, dy = dot.y - pointer.y
          const d = Math.hypot(dx, dy) || 1
          if (d < radius) {
            const force = (1 - d / radius) * 2.6 / d
            dot.vx += dx * force
            dot.vy += dy * force
          }
        }
        dot.vx = (dot.vx + (dot.homeX - dot.x) * .05) * .84
        dot.vy = (dot.vy + (dot.homeY - dot.y) * .05) * .84
        dot.x += dot.vx
        dot.y += dot.vy
        const offset = Math.abs(dot.x - dot.homeX) + Math.abs(dot.y - dot.homeY)
        if (Math.abs(dot.vx) + Math.abs(dot.vy) > .02 || (!pointer && offset > .05)) moving = true
        else if (!pointer) {
          dot.x = dot.homeX
          dot.y = dot.homeY
          dot.vx = dot.vy = 0
        }
        ctx.fillStyle = dot.accent ? accent : offset < 1 ? ink : colors[Math.min(16, Math.round(offset / 2))]
        ctx.beginPath()
        ctx.arc(dot.x, dot.y, dot.radius, 0, Math.PI * 2)
        ctx.fill()
      }
      if (moving || ring) frame = requestAnimationFrame(draw)
    }
    const wake = () => {
      if (!frame && dots.length) frame = requestAnimationFrame(draw)
    }
    const move = (e: PointerEvent) => {
      if (e.pointerType === "touch") return
      pointer = { x: e.offsetX, y: e.offsetY }
      wake()
    }
    const leave = () => {
      pointer = undefined
      wake()
    }
    const ripple = (e: PointerEvent) => {
      ring = { x: e.offsetX, y: e.offsetY, start: performance.now() }
      wake()
    }
    const layout = () => {
      cancelAnimationFrame(frame)
      frame = 0
      pointer = ring = undefined
      dots = []
      canvas.hidden = true
      if (!visible || !motion.matches || !image.naturalWidth) return
      const css = getComputedStyle(canvas)
      ink = css.color
      accent = css.getPropertyValue("--accent").trim()
      colors = Array.from({ length: 17 }, (_, i) =>
        `color-mix(in srgb, ${ink}, ${accent} ${i * 100 / 16}%)`)
      const { clientWidth: width, clientHeight: height } = box
      const dpr = Math.min(devicePixelRatio, 2)
      canvas.width = Math.round(width * dpr)
      canvas.height = Math.round(height * dpr)
      canvas.hidden = false
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
      dots = sample(image, width, height)
      draw(performance.now())
    }

    const resize = new ResizeObserver(layout)
    const observer = new IntersectionObserver(([entry]) => {
      visible = entry.isIntersecting
      layout()
    })
    resize.observe(box)
    observer.observe(box)
    motion.addEventListener("change", layout)
    scheme.addEventListener("change", layout)
    canvas.addEventListener("pointermove", move)
    canvas.addEventListener("pointerleave", leave)
    canvas.addEventListener("pointerdown", ripple)
    image.onload = layout
    image.src = "data:image/svg+xml," + encodeURIComponent(wordmark)
    return () => {
      image.onload = null
      resize.disconnect()
      observer.disconnect()
      motion.removeEventListener("change", layout)
      scheme.removeEventListener("change", layout)
      canvas.removeEventListener("pointermove", move)
      canvas.removeEventListener("pointerleave", leave)
      canvas.removeEventListener("pointerdown", ripple)
      cancelAnimationFrame(frame)
    }
  }, [])

  return <div className="halftone" aria-hidden="true">
    <canvas ref={ref} hidden />
    <div dangerouslySetInnerHTML={{ __html: wordmark }} />
  </div>
}
