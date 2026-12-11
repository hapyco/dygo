# Entity action inputs

Declare inputs in an Entity action definition to validate data before the
handler runs and render a standard Studio dialog. Use Field names in the
JSON object supplied to `EntityActionCall.Input`.

```go
definition := dygo.EntityActionDefinition{
    Name:      "reject",
    Label:     "Reject",
    Selection: dygo.ActionSelectionRecord,
    Confirm:   "Reject this claim?",
    Inputs: []dygo.EntityActionInput{
        {Name: "reason", Label: "Reason", Type: "long-text", Required: true},
        {
            Name: "priority",
            Label: "Priority",
            Type: "select",
            Default: "normal",
            Options: &dygo.EntityActionInputOptions{Values: []string{"normal", "urgent"}},
        },
    },
}

err := registry.RegisterEntity("expenses", "claim", definition, func(ctx context.Context, call dygo.EntityActionCall) (any, error) {
    var input struct {
        Reason   string `json:"reason"`
        Priority string `json:"priority"`
    }
    if err := json.Unmarshal(call.Input, &input); err != nil {
        return nil, err
    }
    // Use call.Records for the action.
    return nil, nil
})
```

Supported types are `text`, `long-text`, `email`, `phone`, `int`,
`bigint`, `decimal`, `currency`, `boolean`, `date`, `datetime`,
`time`, `select`, and `link`. Select inputs require `Options.Values`.
Link inputs require `Options.Entity`. Set `Options.App` for a target in
another App. A Link value is the target Record name. The actor needs permission
to read that target Record.

An omitted input uses its default when one is declared. An explicit `null`
clears an optional input and does not use the default. Required text, select,
and Link inputs cannot be empty. For numeric and boolean inputs, dygo accepts
the same scalar values and strings as Record inputs and supplies JSON numbers
and booleans to the handler. `int` uses the 32-bit PostgreSQL range and
`bigint` uses the 64-bit range. The metadata API encodes `bigint`,
`decimal`, and `currency` defaults as strings so clients can preserve
their precision.

POST requests use the normal action endpoint.

```json
{"records":[42],"input":{"reason":"Receipt is missing","priority":"urgent"}}
```

The selection still determines the required Record IDs. Missing values,
unknown fields, invalid types, and unavailable Link targets return
`validation_error` with `details.field`. The handler does not run.
Existing action definitions without an `Inputs` declaration keep their
app-owned raw JSON contract.

The metadata API returns only actions granted to the current user. A grant can
include Record conditions. The action still checks those conditions for each
selected Record when it runs.
