// Helpers for rendering inline [第N页] page citations on wiki pages.
//
// The page body keeps plain-text [第N页] markers (editable, diffable). The
// reader renders the nth marker as a citation chip bound to the matching
// sidecar entry (if any) and resolves it against the backend /wiki/sources
// endpoint when clicked.

export const WIKI_CITATION_MARKER_RE = /\[第(\d+)页\]/g

export interface WikiCitationCandidate {
  doc_id: string
  page: number
  chunk_ids: string[]
}

export interface WikiCitationEntry {
  index: number
  marker: string
  page: number
  doc_id: string
  chunk_ids: string[]
  locator_hash?: string
  candidates?: WikiCitationCandidate[]
}

export interface WikiCitationSource {
  slug: string
  index: number
  page: number
  doc_id: string
  chunk_ids: string[]
  locators?: Array<Record<string, unknown>>
  quote?: string
}

/** Number of inline markers a page body contains. */
export function countCitationMarkers(content: string): number {
  const matches = String(content || '').match(WIKI_CITATION_MARKER_RE)
  return matches ? matches.length : 0
}

/** Whether a page has a usable sidecar that lines up with its body. */
export function hasAlignedCitations(content: string, citations: WikiCitationEntry[] | undefined | null): boolean {
  const entries = citations || []
  if (entries.length === 0) return false
  if (entries.length !== countCitationMarkers(content)) return false
  const pages: number[] = []
  for (const m of String(content || '').matchAll(WIKI_CITATION_MARKER_RE)) {
    pages.push(parseInt(m[1], 10))
  }
  for (let i = 0; i < entries.length; i++) {
    if (entries[i].index !== i || entries[i].page !== pages[i]) return false
  }
  return true
}

/**
 * Convert plain-text [第N页] markers into clickable chip links, assigning each
 * chip its zero-based marker index (the citation sidecar lookup key). Markers
 * inside fenced code blocks or inline code are left untouched so literal
 * content is not decorated.
 */
export function linkCitationMarkers(content: string): string {
  const lines = String(content || '').split('\n')
  let inFence = false
  // The citation sidecar indexes every marker in body order, including any
  // that happen to sit inside code, so keep the same numbering while leaving
  // code markers unlinked.
  let index = 0
  const advanceIndex = (segment: string) => {
    const found = segment.match(new RegExp(WIKI_CITATION_MARKER_RE.source, 'g'))
    if (found) index += found.length
  }
  const out = lines.map(line => {
    if (/^\s*(```|~~~)/.test(line)) {
      inFence = !inFence
      return line
    }
    if (inFence) {
      advanceIndex(line)
      return line
    }
    // Split on inline code spans and only transform non-code segments.
    return line.split(/(`+[^`]*`+)/).map((seg, idx) => {
      if (idx % 2 === 1) {
        advanceIndex(seg)
        return seg
      }
      return seg.replace(WIKI_CITATION_MARKER_RE, (_m, rawPage: string) => {
        const page = parseInt(rawPage, 10)
        const markerIndex = index++
        return `<a href="#" class="wiki-citation-chip" data-citation-index="${markerIndex}" data-citation-page="${page}">第${page}页</a>`
      })
    }).join('')
  })
  return out.join('\n')
}
