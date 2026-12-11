import type { EntityActionInput, MetadataField } from '@/features/metadata/metadata.api'
import type { RecordData } from './records.api'

export function actionInputFields(inputs: EntityActionInput[], appName: string): MetadataField[] {
  return inputs.map((input, position) => ({
    ...input,
    required: input.required ?? false,
    unique: false,
    index: false,
    stored: false,
    'write-only': false,
    listable: false,
    'name-renderable': false,
    filter: { operators: [] },
    position,
    // An unqualified Link targets the App that owns the action.
    options: input.type === 'link' && input.options && typeof input.options === 'object'
      ? { ...input.options, app: (input.options as { app?: string }).app || appName }
      : input.options,
  }))
}

export function actionInputDefaults(inputs: EntityActionInput[]): RecordData {
  return Object.fromEntries(inputs.map((input) => [
    input.name,
    input.default ?? (input.type === 'boolean' ? false : ''),
  ]))
}

export function actionInputPayload(inputs: EntityActionInput[], draft: RecordData) {
  const values: RecordData = {}
  const errors: Record<string, string> = {}
  for (const input of inputs) {
    const value = draft[input.name]
    if (value === undefined || value === null || (typeof value === 'string' && value.trim() === '')) {
      if (input.required) errors[input.name] = 'This field is required.'
      else if (input.default !== undefined) values[input.name] = null
      continue
    }
    if (input.type === 'bigint') {
      const text = String(value)
      if (!/^-?\d+$/.test(text) || (typeof value === 'number' && !Number.isSafeInteger(value))) {
        errors[input.name] = 'Enter a whole number.'
        continue
      }
      const number = BigInt(text)
      if (number < -9223372036854775808n || number > 9223372036854775807n) {
        errors[input.name] = 'Enter a number within the 64-bit integer range.'
      } else {
        // JSON numbers cannot safely represent all 64-bit integers in JavaScript.
        values[input.name] = number.toString()
      }
      continue
    }
    if (input['value-kind'] === 'integer' && input.type !== 'link') {
      const number = Number(value)
      if (!Number.isSafeInteger(number)) errors[input.name] = 'Enter a whole number.'
      else values[input.name] = number
      continue
    }
    if (input['value-kind'] === 'number') {
      let text = String(value).trim().replace(/^\+/, '')
      text = text.replace(/^(-?)\./, '$10.')
      if (!/^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?$/.test(text) || !Number.isFinite(Number(text))) {
        errors[input.name] = 'Enter a number.'
      } else {
        // Preserve decimal precision until the server validates the value.
        values[input.name] = text
      }
      continue
    }
    values[input.name] = value
  }
  return { values, errors }
}
