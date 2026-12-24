<template>
  <section v-if="items.length" class="wiki-evidence">
    <h3 class="wiki-evidence-title">{{ $t('knowledgeEditor.wikiBrowser.evidenceTitle') }}</h3>
    <ul class="wiki-evidence-list">
      <li v-for="item in items" :key="item.chunk_id" class="wiki-evidence-item">
        <button type="button" class="wiki-evidence-button" @click="emit('open', item)">
          <span class="wiki-evidence-doc">{{ docTitle(item.doc_id) }}</span>
          <span v-if="item.page" class="wiki-evidence-page">
            {{ $t('knowledgeEditor.wikiBrowser.evidencePage', { page: item.page }) }}
          </span>
          <span v-else class="wiki-evidence-page wiki-evidence-page-unknown">
            {{ $t('knowledgeEditor.wikiBrowser.evidencePageUnknown') }}
          </span>
          <span v-if="item.quote" class="wiki-evidence-quote">{{ item.quote }}</span>
        </button>
      </li>
    </ul>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { getWikiPageEvidence, type WikiEvidenceItem } from '@/api/wiki'

const props = defineProps<{
  kbId: string
  slug: string
  sourceRefs?: string[]
  enabled?: boolean
}>()

const emit = defineEmits<{
  open: [item: WikiEvidenceItem]
}>()

const items = ref<WikiEvidenceItem[]>([])
let requestSeq = 0

const titleById = computed(() => {
  const map = new Map<string, string>()
  for (const ref of props.sourceRefs || []) {
    const pipe = ref.indexOf('|')
    if (pipe > 0) map.set(ref.slice(0, pipe), ref.slice(pipe + 1))
  }
  return map
})

function docTitle(docId: string): string {
  return titleById.value.get(docId) || docId
}

async function load() {
  const seq = ++requestSeq
  if (!props.enabled || !props.slug) {
    items.value = []
    return
  }
  try {
    const res: any = await getWikiPageEvidence(props.kbId, props.slug)
    if (seq !== requestSeq) return
    const data = res?.data ?? res
    items.value = Array.isArray(data?.items) ? data.items : []
  } catch {
    if (seq !== requestSeq) return
    items.value = []
  }
}

watch(() => [props.kbId, props.slug, props.enabled], () => void load(), { immediate: true })
</script>

<style scoped lang="less">
.wiki-evidence {
  margin-top: 16px;
  border-top: 1px solid var(--td-component-stroke);
  padding-top: 12px;
}

.wiki-evidence-title {
  margin: 0 0 8px;
  font-size: var(--app-text-base);
  font-weight: 600;
  color: var(--td-text-color-primary);
}

.wiki-evidence-list {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.wiki-evidence-button {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 6px 10px;
  width: 100%;
  padding: 8px 10px;
  border: 1px solid var(--td-component-border);
  border-radius: var(--app-radius-sm);
  background: var(--td-bg-color-secondarycontainer);
  color: var(--td-text-color-primary);
  text-align: left;
  cursor: pointer;
  font: inherit;

  &:hover {
    border-color: var(--td-brand-color);
    background: var(--td-brand-color-light);
  }
}

.wiki-evidence-doc {
  font-weight: 500;
  color: var(--td-brand-color);
}

.wiki-evidence-page {
  padding: 0 6px;
  border-radius: 10px;
  background: var(--td-bg-color-container);
  color: var(--td-brand-color);
  font-size: var(--app-text-sm);
}

.wiki-evidence-page-unknown {
  color: var(--td-text-color-secondary);
}

.wiki-evidence-quote {
  flex: 1 0 100%;
  color: var(--td-text-color-secondary);
  font-size: var(--app-text-md);
  line-height: 1.5;
  overflow-wrap: anywhere;
}
</style>
