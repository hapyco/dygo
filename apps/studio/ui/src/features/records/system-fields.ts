import type { MetadataField, MetadataNaming } from '@/features/metadata/metadata.api'

const hiddenSystemFields = new Set(['id', 'created-at', 'updated-at'])
const hiddenCollectionFields = new Set([
  'id',
  'name',
  'created-at',
  'updated-at',
  'parent-entity-id',
  'parent_entity_id',
  'parent-record-id',
  'parent_record_id',
  'parent-field-id',
  'parent_field_id',
  'ordinal',
])

// Manual names come from system metadata. Forms and CSV imports submit
// them through the same Record creation contract.
export function recordInputFields(fields: MetadataField[], systemFields: MetadataField[], naming?: MetadataNaming) {
  if (naming?.strategy !== 'manual') return fields
  const name = systemFields.find((field) => field.name === 'name')
  return name ? [{ ...name, label: naming.label || name.label, required: true }, ...fields] : fields
}

export function isRecordSystemField(name: string, systemFields: MetadataField[]): boolean {
  return systemFields.some((field) => field.name === name)
}

export function isHiddenRecordFormField(name: string, systemFields: MetadataField[]): boolean {
  return isRecordSystemField(name, systemFields) && hiddenSystemFields.has(name)
}

export function isHiddenRecordSubmitField(name: string, systemFields: MetadataField[]): boolean {
  return isRecordSystemField(name, systemFields) && hiddenSystemFields.has(name)
}

export function isHiddenCollectionField(field: MetadataField): boolean {
  return field.type === 'collection' || hiddenCollectionFields.has(field.name)
}

export function recordFieldLabel(field: MetadataField): string {
  return field.label || field.name
}

export function recordSystemListColumns(fields: MetadataField[] = []) {
  return fields
    .filter((field) => !hiddenSystemFields.has(field.name) && field.listable && !field['write-only'])
    .map((field) => ({
      key: field.name,
      label: field.name === 'name' ? 'ID' : recordFieldLabel(field),
      source: field.name === 'name' ? 'name' as const : 'system' as const,
      cellType: field.studio?.display || 'text',
      sortable: true,
      field,
    }))
}
