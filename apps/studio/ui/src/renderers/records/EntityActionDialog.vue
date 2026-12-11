<script setup lang="ts">
import { computed, ref, watch } from 'vue'

import { Button, Dialog } from '@dygo/ui'
import { ApiClientError } from '@/features/api/client'
import type { EntityActionDefinition } from '@/features/metadata/metadata.api'
import { actionInputDefaults, actionInputFields, actionInputPayload } from '@/features/records/action-inputs'
import type { RecordData } from '@/features/records/records.api'
import RecordFormRenderer from './RecordFormRenderer.vue'

const props = defineProps<{
  action: EntityActionDefinition | null
  appName: string
  entity: string
  entityKey: string
  busy: boolean
  run: (input: RecordData) => Promise<void>
}>()

const emit = defineEmits<{
  close: []
}>()

const fields = computed(() => actionInputFields(props.action?.inputs ?? [], props.appName))
const draft = ref<RecordData>({})
const errors = ref<Record<string, string>>({})
const error = ref('')

watch(() => props.action, (action) => {
  draft.value = actionInputDefaults(action?.inputs ?? [])
  errors.value = {}
  error.value = ''
})

async function submit() {
  if (!props.action || props.busy) return
  error.value = ''
  const result = actionInputPayload(props.action.inputs ?? [], draft.value)
  errors.value = result.errors
  if (Object.keys(errors.value).length) return
  try {
    await props.run(result.values)
    emit('close')
  } catch (cause) {
    if (cause instanceof ApiClientError && typeof cause.details?.field === 'string'
      && fields.value.some((field) => field.name === cause.details?.field)) {
      errors.value = { [cause.details.field]: cause.message }
    } else {
      error.value = cause instanceof Error ? cause.message : 'The action could not be completed.'
    }
  }
}
</script>

<template>
  <Dialog
    :open="Boolean(action)"
    :title="action?.label"
    :description="action?.confirm"
    :panel-attrs="action?.confirm ? {} : { 'aria-describedby': undefined }"
    :dismissible="!busy"
    panel-class="entity-action-dialog"
    overlay-class="entity-action-dialog__overlay"
    @update:open="!$event && !busy && emit('close')"
  >
    <template v-if="action">
      <p v-if="error" class="entity-action-dialog__error" role="alert">{{ error }}</p>
      <RecordFormRenderer
        :entity="entity"
        :app-name="appName"
        :entity-key="entityKey"
        :entity-label="action.label"
        :fields="fields"
        mode="new"
        :model-value="draft"
        :field-errors="errors"
        :disabled="busy"
        :show-related-actions="false"
        @update:model-value="draft = $event"
        @submit.prevent="submit"
      />
      <div class="entity-action-dialog__actions">
        <Button type="button" variant="secondary" size="sm" :disabled="busy" @click="emit('close')">Cancel</Button>
        <Button type="button" :variant="action.danger ? 'danger' : 'primary'" size="sm" :loading="busy" :disabled="busy" @click="submit">{{ action.label }}</Button>
      </div>
    </template>
  </Dialog>
</template>

<style>
.entity-action-dialog__overlay {
  position: fixed;
  inset: 0;
  z-index: 80;
  background: var(--studio-overlay);
}
.entity-action-dialog {
  position: fixed;
  z-index: 81;
  top: 50%;
  left: 50%;
  width: min(calc(100vw - 32px), 480px);
  max-height: min(calc(100vh - 32px), 720px);
  overflow-y: auto;
  transform: translate(-50%, -50%);
  border: 1px solid var(--studio-border);
  border-radius: var(--studio-radius-sheet);
  box-shadow: var(--studio-shadow);
  padding: 18px;
}
.entity-action-dialog__error { color: var(--studio-danger); font-size: 13px; }
.entity-action-dialog__actions { display: flex; justify-content: flex-end; flex-wrap: wrap; gap: 8px; }
</style>
