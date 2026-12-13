// End the ring inside the stem so no dark pixels bleed past its outer edge.
function letter(cx: number, height: number, stem = "currentColor") {
  return `<g transform="translate(${cx} 34)">
    <path fill-rule="evenodd" d="M11.4 -15.2A19 19 0 1 0 11.4 15.2Z M9 0A9 9 0 1 0 -9 0A9 9 0 1 0 9 0Z" fill="currentColor"/>
    <rect x="9" y="${20 - height}" width="10" height="${height}" fill="${stem}"/>
  </g>`
}

export const letters = letter(19, 40) + letter(66, 54) + letter(113, 40, "var(--accent, #7842c5)")

export const wordmark = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 132 54" aria-hidden="true">${letters}</svg>`
