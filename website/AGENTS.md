# Ada website

- From the repository root, run `npm run dev` for Vite. Stop it before running `npm run preview -w website` after a build. Both servers use port 3232.
- TanStack Start and Fumadocs use the first top-level heading of each guide as its title. Set navigation order in `src/chapters.ts`.
- `npm run build` downloads the model catalog from `models.dev`. Keep `public/v1/`, `public/og.png`, `src/routeTree.gen.ts` and `dist/` generated and untracked.
- After changing Markdown processing, check the rendered page and its anchors alongside `/docs/<slug>.md`, `/llms.txt` and `/llms-full.txt` in the local preview.
