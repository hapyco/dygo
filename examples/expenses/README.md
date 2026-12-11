# Expense claims example

This example is a dygo Business App. Employees submit claims with a required
receipt. A manager approves or rejects each pending claim and supplies a reason.
The action sends an in-app notification to the employee. Departments are
seeded by idempotent fixtures.

## Run

The dygo project maintains this example in `examples/expenses`. It uses the
SDK and Studio from this checkout. Use Go 1.26.2 or later, PostgreSQL 18,
Node.js and pnpm. Open two terminals at the repository root.

Start Studio in the first terminal.

```sh
cd apps/studio/ui
pnpm install --frozen-lockfile
pnpm dev
```

In the second terminal, create a temporary project. The local module
replacement keeps the CLI, the SDK and the example on the same revision.

```sh
repo=$PWD
work=$(mktemp -d)
go build -o "$work/dygo" ./cmd/dygo
cd "$work"
./dygo new expensesdemo --module example.com/expensesdemo --skip-tidy
cd expensesdemo
go mod edit -replace github.com/hapyco/dygo="$repo"
cp -R "$repo/examples/expenses" apps/expenses
../dygo hook sync
go mod tidy
go build -o ./dygo ./cmd/dygo
./dygo app validate
./dygo entity validate
./dygo access validate
./dygo fixture validate
pwd
```

Set `DATABASE_URL` to a new local development database in the secret editor.
See [Database](../../docs/database.md). Run the project binary to load the
registered claim hook and actions.

```sh
./dygo secret edit
./dygo db prepare
./dygo setup
./dygo dev --studio-dev-url http://127.0.0.1:6791
```

Open the URL printed by `./dygo dev` and sign in as the Administrator.

## Smoke check

1. Create two users in Studio. Give both `studio-member`. Give one
   `expense-employee` and the other `expense-manager`.
2. As an administrator, create an Employee with the employee user, a seeded
   Department, and the manager user.
3. Sign in as the employee and create an Expense Claim. Select the Employee,
   enter a description and amount, and attach a receipt.
4. Sign in as the manager. Open the claim and choose **Approve** or **Reject**.
   Enter a reason and submit it.
5. Sign in as the employee and check the claim's status, decision note and
   notification. A second decision must fail.

Role assignments and users are operator-managed. The example does not include
shared login credentials. The example is intended for local development.

## Import sample data

In a third terminal, go to the project directory printed by `pwd` and run
`./dygo worker`. As the Administrator or manager, open Department in Studio.
Select **Import CSV**, then **Choose CSV file**. Select
[`data/departments.csv`](data/departments.csv) and click **Import records**.
The file adds Sales and Engineering. Upload the same file again with the
same user. Select **View previous import** and check that two rows succeeded.
No new Job should start. If you select **Import again**, the unique Department
names and codes will cause both rows to fail.

The `decision` registrar defines both actions in one package. `dygo hook sync`
discovers the registrar and the claim hook. To preview a new action, run
`./dygo generate action expenses/claim/request-review --dry-run`.
