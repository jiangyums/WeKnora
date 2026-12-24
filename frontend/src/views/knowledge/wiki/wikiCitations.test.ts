import assert from 'node:assert/strict'
import test from 'node:test'
import { countCitationMarkers, hasAlignedCitations, linkCitationMarkers } from './wikiCitations.ts'

test('countCitationMarkers counts plain-text page markers only up to all occurrences', () => {
  assert.equal(countCitationMarkers('事实一[第3页]，事实二[第12页]。[第3页]'), 3)
  assert.equal(countCitationMarkers('没有标记'), 0)
})

test('linkCitationMarkers turns markers into indexed chips in body order', () => {
  const html = linkCitationMarkers('第一句[第2页]与第二句[第7页]')
  assert.match(html, /data-citation-index="0" data-citation-page="2"/)
  assert.match(html, /data-citation-index="1" data-citation-page="7"/)
  assert.match(html, /class="wiki-citation-chip"/)
  assert.ok(!html.includes('[第2页]'))
})

test('linkCitationMarkers leaves fenced code and inline code untouched', () => {
  const md = '正文[第1页]\n```\n代码[第2页]\n```\n内联 `[第3页]` 与正文[第4页]'
  const html = linkCitationMarkers(md)
  assert.ok(html.includes('代码[第2页]'))
  assert.ok(html.includes('`[第3页]`'))
  assert.match(html, /data-citation-index="3" data-citation-page="4"/)
  assert.equal(countCitationMarkers(md), 4)
})

test('hasAlignedCitations validates count, index and page order', () => {
  const content = '甲[第3页]乙[第9页]'
  assert.equal(hasAlignedCitations(content, [
    { index: 0, marker: '第3页', page: 3, doc_id: 'd', chunk_ids: ['c1'] },
    { index: 1, marker: '第9页', page: 9, doc_id: 'd', chunk_ids: ['c2'] },
  ]), true)
  // wrong page
  assert.equal(hasAlignedCitations(content, [
    { index: 0, marker: '第4页', page: 4, doc_id: 'd', chunk_ids: ['c1'] },
    { index: 1, marker: '第9页', page: 9, doc_id: 'd', chunk_ids: ['c2'] },
  ]), false)
  // wrong count
  assert.equal(hasAlignedCitations(content, [
    { index: 0, marker: '第3页', page: 3, doc_id: 'd', chunk_ids: ['c1'] },
  ]), false)
  // no sidecar
  assert.equal(hasAlignedCitations(content, []), false)
  // no markers and no sidecar
  assert.equal(hasAlignedCitations('纯文本', []), false)
})
