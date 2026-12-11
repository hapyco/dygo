# Record errors

RecordData and SystemRecordWriter return `dygo.RecordError` for Record failures.
Use `errors.As` to inspect the code and safe details.

```go
var recordErr dygo.RecordError
if errors.As(err, &recordErr) {
    switch recordErr.Code {
    case dygo.RecordErrorNotFound:
        // Handle a missing Record.
    case dygo.RecordErrorValidation, dygo.RecordErrorConstraintViolation:
        // Reject invalid input or a conflicting Record.
    case dygo.RecordErrorPermissionDenied:
        // Deny access.
    case dygo.RecordErrorUnavailable:
        // Retry only when the operation is safe to repeat.
    }
}
```

`dygo.IsRecordError(err, code)` matches through wrapping. Other codes are
`RecordErrorInvalidRequest`, `RecordErrorSchemaNotReady`, and
`RecordErrorInternal`. Safe details can include `app`, `entity`, `field`,
`constraint`, `id`, and `record-id`. Details depend on the failure. Database
queries, driver errors, values and credentials do not cross this boundary.

Record operations inside `RecordData.Transaction` use the same contract.
Errors returned by the callback keep their identity. Cancellation and deadlines
remain compatible with `errors.Is(err, context.Canceled)` and
`errors.Is(err, context.DeadlineExceeded)`.
