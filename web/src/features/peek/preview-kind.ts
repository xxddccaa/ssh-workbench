export function isMarkdownPath(value: string): boolean {
  return /\.(md|markdown|mdx)$/i.test(value)
}

export function isHtmlPath(value: string): boolean {
  return /\.(html|htm)$/i.test(value)
}

export function isRenderablePath(value: string): boolean {
  return isMarkdownPath(value) || isHtmlPath(value)
}
