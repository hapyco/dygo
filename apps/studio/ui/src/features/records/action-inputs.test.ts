import assert from 'node:assert/strict'
import test from 'node:test'
import { actionInputDefaults, actionInputFields, actionInputPayload } from './action-inputs.ts'

const input = (name: string, type: string, kind: string, options: Record<string, unknown> = {}) => ({
  name, label: name, type, 'value-kind': kind, studio: { editor: type, display: type }, ...options,
})

test('action input conversion keeps values typed and resolves relative Links to the owning App', () => {
  const fields = [
    input('amount', 'decimal', 'number', { required: true, default: 2 }),
    input('quantity', 'int', 'integer'),
    input('approved', 'boolean', 'boolean', { default: false }),
    input('manager', 'link', 'integer', { options: { app: '', entity: 'user' } }),
  ]
  assert.deepEqual(actionInputDefaults(fields), { amount: 2, quantity: '', approved: false, manager: '' })
  assert.deepEqual(actionInputFields(fields, 'expenses')[3].options, { app: 'expenses', entity: 'user' })
  assert.deepEqual(actionInputPayload(fields, { amount: '2.5', quantity: '3', approved: false, manager: 'sara' }), {
    values: { amount: '2.5', quantity: 3, approved: false, manager: 'sara' }, errors: {},
  })
})

test('action input validation catches missing and unsafe values while preserving cleared defaults', () => {
  const fields = [
    input('reason', 'text', 'string', { required: true }),
    input('quantity', 'bigint', 'integer'),
    input('amount', 'decimal', 'number'),
    input('note', 'text', 'string', { default: 'old' }),
  ]
  const result = actionInputPayload(fields, { reason: ' ', quantity: '9223372036854775808', amount: 'abc', note: '' })
  assert.deepEqual(result.values, { note: null })
  assert.deepEqual(result.errors, {
    reason: 'This field is required.', quantity: 'Enter a number within the 64-bit integer range.', amount: 'Enter a number.',
  })
})

test('bigint input preserves exact 64-bit values for Go action handlers', () => {
  const fields = [input('total', 'bigint', 'integer')]
  assert.deepEqual(actionInputPayload(fields, { total: '9223372036854775807' }), {
    values: { total: '9223372036854775807' }, errors: {},
  })
  assert.deepEqual(actionInputPayload(fields, { total: '-9223372036854775808' }), {
    values: { total: '-9223372036854775808' }, errors: {},
  })
})

test('decimal input preserves precision for the action handler', () => {
  const fields = [input('amount', 'decimal', 'number')]
  assert.deepEqual(actionInputPayload(fields, { amount: '0.1234567890123456789' }), {
    values: { amount: '0.1234567890123456789' }, errors: {},
  })
  assert.deepEqual(actionInputPayload(fields, { amount: '.5' }), {
    values: { amount: '0.5' }, errors: {},
  })
})
