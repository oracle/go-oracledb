# VECTOR example

This example creates a table with a `VECTOR(3, FLOAT32)` column, inserts a
`datatype.VectorFloat32`, and fetches it into a Go `[]float32`.

Use Oracle Database 23c or later and an account with `CREATE TABLE` privilege.
The example uses the fixed table name `go_driver_vector_example`; make sure
it does not already exist. The example attempts to drop the table when it
finishes successfully. If it exits early with an error, the table may require
manual cleanup.

From the repository root, set a connection string and run:

```sh
export ORACLE_DSN='username/password@localhost:1521/freepdb1'
go run ./examples/vector
```

Expected output:

```text
VECTOR: [1.5 -2.25 3.75]
```
