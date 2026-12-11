<script setup lang="ts">
import { computed, onBeforeUnmount, ref, shallowRef } from 'vue'

import { Button } from '@/design'
import type { MetadataField } from '@/features/metadata/metadata.api'
import { getImportStatus, startCSVImport, type ImportInfo } from '@/features/records/records.api'
import { encodeCSV, parseCSV } from '@/features/records/csv'

const props = defineProps<{
  entity: string
  appName: string
  entityKey: string
  fields: MetadataField[]
}>()
const emit = defineEmits<{ close: []; imported: [] }>()

const fileInput = ref<HTMLInputElement | null>(null)
const headers = ref<string[]>([])
// CSV rows are immutable after parsing. Avoid creating a Vue proxy for every cell.
const sourceRows = shallowRef<string[][]>([])
const mapping = ref<Record<string, string>>({})
const rowErrors = ref<Record<number, string[]>>({})
const progress = ref(0)
const importing = ref(false)
const importResult = ref<ImportInfo | null>(null)
const duplicate = ref<ImportInfo | null>(null)
const error = ref('')
let request: { csv: string, previousImport?: number, key: string } | undefined
let disposed = false
let pollTimer: ReturnType<typeof window.setTimeout> | undefined
const validRows = computed(() => sourceRows.value.slice(1).map((row, index) => ({ row, index: index + 2 })).filter(({ row }) => row.some((value) => value.trim() !== '')))

function openFilePicker() { fileInput.value?.click() }

function selectFile(event: Event) {
  const target = event.target as HTMLInputElement
  const file = target.files?.[0]
  target.value = ''
  if (!file) return
  error.value = ''
  progress.value = 0
  importResult.value = null
  duplicate.value = null
  rowErrors.value = {}
  const reader = new FileReader()
  reader.onload = () => {
    const parsed = parseCSV(String(reader.result ?? ''))
    const names = (parsed[0] ?? []).map((header) => header.trim())
    if (!names.length || names.includes('') || new Set(names).size !== names.length) {
      headers.value = []
      sourceRows.value = []
      error.value = 'CSV headers must be unique and non-empty.'
      return
    }
    headers.value = names
    sourceRows.value = parsed
    mapping.value = Object.fromEntries(headers.value.map((header) => [header, matchingField(header)]))
    validateRows()
  }
  reader.onerror = () => { error.value = 'The CSV file could not be read.' }
  reader.readAsText(file)
}

function matchingField(header: string): string {
  const normalized = header.trim().toLowerCase()
  return props.fields.find((field) => field.name.toLowerCase() === normalized || field.label.toLowerCase() === normalized)?.name ?? ''
}

function validateRows() {
  const mapped = Object.values(mapping.value).filter(Boolean)
  if (mapped.length === 0) {
    error.value = 'Map at least one column.'
    return
  }
  if (new Set(mapped).size !== mapped.length) {
    error.value = 'Each field can be mapped only once.'
    return
  }
  error.value = ''
  const columnByField = new Map(headers.value.map((header, column) => [mapping.value[header], column]))
  const required = props.fields
    .filter((field) => field.required && field.default == null)
    .map((field) => ({ name: field.name, column: columnByField.get(field.name) }))
  const errors: Record<number, string[]> = {}
  for (const { row, index } of validRows.value) {
    const missing = required.filter(({ column }) => column === undefined || !row[column]?.trim())
    if (missing.length > 0) errors[index] = missing.map(({ name }) => `${name} is required`)
  }
  rowErrors.value = errors
}

async function importRows(previousImport?: number) {
  if (importing.value) return
  validateRows()
  if (error.value || Object.keys(rowErrors.value).length > 0 || validRows.value.length === 0) return
  importing.value = true
  progress.value = 0
  importResult.value = null
  const columns = headers.value.flatMap((header, index) => mapping.value[header] ? [{ index, key: mapping.value[header] }] : [])
  const csv = encodeCSV(validRows.value, columns.map(({ key }) => key), ({ row }, column) => (
    row[columns[column].index]?.trim() ?? ''
  ))
  try {
    if (!request || request.csv !== csv || request.previousImport !== previousImport) {
      request = { csv, previousImport, key: crypto.getRandomValues(new Uint32Array(4)).join('-') }
    }
    const queued = await startCSVImport(props.appName, props.entityKey, new Blob([csv], { type: 'text/csv' }), request.key, previousImport)
    request = undefined
    if (queued.duplicate) {
      duplicate.value = queued
      importing.value = false
      return
    }
    duplicate.value = null
    await checkImport(queued)
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : 'Import could not start.'
    importing.value = false
  }
}

async function checkImport(info: ImportInfo) {
  if (disposed) return
  importing.value = true
  importResult.value = info
  error.value = ''
  try {
    const result = await getImportStatus(info.id, 'summary')
    if (disposed) return
    importResult.value = result
    if (duplicate.value) duplicate.value = result
    const total = result['total-rows']
    progress.value = total > 0 ? Math.round(result['processed-rows'] / total * 100) : 100
    if (result.status === 'queued' || result.status === 'running') {
      pollTimer = window.setTimeout(() => checkImport(result), 1000)
      return
    }

    if (result['failed-rows'] > 0) {
      // TODO(imports): Add a failed-row filter to the SDK and API for large imports.
      const { rows } = await getImportStatus(result.id)
      if (disposed) return
      rowErrors.value = Object.fromEntries((rows ?? []).flatMap((row) => (
        row.error ? [[row['row-number'] + 1, [row.error]]] : []
      )))
    }
    if (result['succeeded-rows'] > 0) emit('imported')
    if (result.status === 'succeeded' && !duplicate.value) emit('close')
  } catch {
    error.value = 'Import progress is unavailable.'
  }
  importing.value = false
}

onBeforeUnmount(() => {
  disposed = true
  window.clearTimeout(pollTimer)
})
</script>

<template>
  <section class="csv-import" aria-labelledby="csv-import-title">
    <div class="csv-import__heading"><div><h2 id="csv-import-title">Import CSV</h2></div><Button variant="ghost" size="sm" @click="emit('close')">Close</Button></div>
    <input ref="fileInput" class="csv-import__file" type="file" accept=".csv,text/csv" @change="selectFile" />
    <Button variant="secondary" size="sm" :disabled="importing" @click="openFilePicker">Choose CSV file</Button>
    <div v-if="headers.length > 0" class="csv-import__mapping">
      <label v-for="header in headers" :key="header">{{ header }}
        <select v-model="mapping[header]" :disabled="importing || Boolean(importResult) || Boolean(duplicate)" @change="validateRows">
          <option value="">Skip column</option><option v-for="field in fields" :key="field.name" :value="field.name">{{ field.label }}</option>
        </select>
      </label>
    </div>
    <p v-if="error" class="csv-import__error" role="alert">{{ error }}</p>
    <template v-if="duplicate">
      <p class="csv-import__summary" role="status">
        <template v-if="importResult && !error">Import #{{ duplicate.id }} · {{ duplicate['processed-rows'] }} of {{ duplicate['total-rows'] }} rows processed.</template>
        <template v-else>This file was submitted{{ duplicate['created-at'] ? ` on ${new Date(duplicate['created-at']).toLocaleDateString()}` : '' }}.</template>
        {{ duplicate['succeeded-rows'] }} created, {{ duplicate['failed-rows'] }} failed.
        <template v-if="duplicate.status === 'queued' || duplicate.status === 'running'">Import {{ duplicate.status }}.</template>
      </p>
      <div class="csv-import__actions">
        <Button v-if="!importResult || error" variant="primary" size="sm" :disabled="importing" @click="checkImport(duplicate)">View previous import</Button>
        <Button variant="secondary" size="sm" :disabled="importing" @click="importRows(duplicate.id)">Import again</Button>
      </div>
    </template>
    <p v-if="importResult?.status === 'failed' && (!duplicate || importResult.error)" class="csv-import__error" role="alert">
      {{ importResult.error || `${importResult['succeeded-rows']} of ${importResult['total-rows']} rows imported. ${importResult['failed-rows']} failed.` }}
    </p>
    <p v-else-if="validRows.length > 0 && !duplicate" class="csv-import__summary">{{ validRows.length }} rows · {{ progress }}% complete</p>
    <ul v-if="Object.keys(rowErrors).length > 0" class="csv-import__errors"><li v-for="(messages, row) in rowErrors" :key="row">Row {{ row }}: {{ messages.join(', ') }}</li></ul>
    <Button v-if="importResult && !duplicate && error" variant="secondary" size="sm" :loading="importing" @click="checkImport(importResult)">Check status</Button>
    <Button v-if="!importResult && !duplicate" variant="primary" size="sm" :disabled="validRows.length === 0 || Object.keys(rowErrors).length > 0" :loading="importing" @click="importRows()">Import records</Button>
  </section>
</template>

<style scoped>
.csv-import { display: grid; gap: 12px; border: 1px solid var(--studio-border); background: var(--studio-surface); padding: 14px; }
.csv-import__heading { display: flex; justify-content: space-between; gap: 12px; }
.csv-import h2 { margin: 0; font-size: 15px; }
.csv-import p { margin: 4px 0 0; color: var(--studio-text-muted); font-size: 12px; }
.csv-import__file { position: absolute; width: 1px; height: 1px; overflow: hidden; clip: rect(0 0 0 0); }
.csv-import__mapping { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 8px; }
.csv-import__mapping label { display: grid; gap: 4px; color: var(--studio-text-muted); font-size: 11px; }
.csv-import select { min-height: var(--studio-control-height-sm); border: 1px solid var(--studio-border); border-radius: var(--studio-radius-control); background: var(--studio-control-bg); color: var(--studio-text); padding: 0 6px; }
.csv-import__errors, .csv-import__error { margin: 0; color: var(--studio-danger); font-size: 12px; }
.csv-import__errors { padding-left: 18px; }
.csv-import__actions { display: flex; gap: 8px; }
</style>
