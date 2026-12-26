/**
 * Normalizes CRLF to LF for comparison with a zero-allocation fast path when
 * the string does not contain CRLF sequences.
 */
export function normalizeLineEndingsForCompare(value: string): string {
  return value.includes('\r\n') ? value.replace(/\r\n/g, '\n') : value
}

/**
 * Converts mixed CRLF and lone CR line endings to LF while leaving clean LF
 * text untouched without allocating a new string.
 */
export function convertMixedToLF(value: string): string {
  if (!value.includes('\r')) return value
  return value.replace(/\r\n/g, '\n').replace(/\r/g, '\n')
}

/**
 * Checks whether editor content differs from the pre-normalized baseline
 * document without copying large LF buffers on every keystroke.
 */
export function isEditorContentDirty(
  content: string,
  baselineContent: string,
  convertedToLF: boolean,
  lockedReadOnly = false,
): boolean {
  if (lockedReadOnly) return false
  if (convertedToLF) return true
  if (content === baselineContent) return false
  if (!content.includes('\r')) return content !== baselineContent
  return normalizeLineEndingsForCompare(content) !== baselineContent
}
