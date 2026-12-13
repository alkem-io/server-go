# Whiteboard preview third-party notices

The unchanged browser-fork font files in the Go renderer are from
`alkem-io/excalidraw-yjs` 0.5.6 (source
`90b57f27faa35b570844c2f277e277cf450a7e73`). Aster's embedded fallback fonts
and separately bundled Noto Sans CJK JP retain their own licenses.
Noto Color Emoji is bundled unmodified as `fonts/Noto/Noto-COLRv1.ttf`
in `fonts.zip`, from [v2.051](https://github.com/googlefonts/noto-emoji/tree/8998f5dd683424a73e2314a8c1f1e359c19e8742).
Its SHA-256 is `0ae57fe58645638523ba35f388d93739d292539a9acb84df5700c81b1e1a28d2`.
See `NotoColorEmoji.txt` for its license.
The notices here ship in the runtime image. Dependencies are pinned in
`go.mod`.

The renderer's pressure-stroke projection includes a port of portions of
Perfect Freehand's MIT-licensed geometry. See `Perfect-Freehand.txt`.
