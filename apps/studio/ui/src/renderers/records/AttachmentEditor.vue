<script setup lang="ts">
import { ref } from 'vue'

import { Button, Field } from '@dygo/ui'

const props = withDefaults(defineProps<{
  id: string
  label: string
  modelValue: string | File
  required?: boolean
  disabled?: boolean
  readonly?: boolean
  error?: string
  upload?: (file: File) => Promise<string>
  allowSelection?: boolean
}>(), {
  disabled: false,
  readonly: false,
  error: '',
  allowSelection: false,
})

const emit = defineEmits<{
  'update:modelValue': [value: string | File]
}>()

const input = ref<HTMLInputElement | null>(null)
const selecting = ref(false)
const uploadError = ref('')

function selectFile() {
  input.value?.click()
}

async function fileSelected(event: Event) {
  const target = event.target as HTMLInputElement
  const file = target.files?.[0]
  if (!file) return
  target.value = ''
  if (props.allowSelection) {
    emit('update:modelValue', file)
    return
  }
  selecting.value = true
  uploadError.value = ''
  try {
    if (!props.upload) return
    emit('update:modelValue', await props.upload(file))
  } catch (error) {
    uploadError.value = error instanceof Error ? error.message : 'File upload failed.'
  } finally {
    selecting.value = false
  }
}
</script>

<template>
  <Field :id="id" :label="label" :required="required" :error="error || uploadError" :disabled="disabled" :readonly="readonly">
    <template #default="{ invalid, describedBy }">
      <div class="attachment-editor__row">
        <input
          :id="id"
          ref="input"
          type="file"
          hidden
          :disabled="disabled || readonly || (!upload && !allowSelection)"
          @change="fileSelected"
        />
        <Button
          type="button"
          variant="secondary"
          size="sm"
          :aria-invalid="invalid"
          :aria-describedby="describedBy"
          :disabled="disabled || readonly || (!upload && !allowSelection)"
          :loading="selecting"
          @click="selectFile"
        >
          Choose file
        </Button>
        <Button v-if="modelValue" type="button" variant="ghost" size="sm" :disabled="disabled || readonly" @click="emit('update:modelValue', '')">
          Clear
        </Button>
      </div>
      <p v-if="typeof modelValue !== 'string'" class="attachment-editor__value">{{ modelValue.name }}</p>
      <a v-else-if="modelValue" class="attachment-editor__value" :href="`/api/v1/files/${encodeURIComponent(modelValue)}`">Download</a>
    </template>
  </Field>
</template>

<style scoped>
.attachment-editor__row { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; }
.attachment-editor__value { margin: 0; color: var(--studio-text); font-size: 13px; overflow-wrap: anywhere; }
</style>
