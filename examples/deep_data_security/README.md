# Deep Data Security example

This OCI-based example demonstrates how Oracle Deep Data Security applies
database authorization to locally managed end users.

The sample application queries an employee table containing names, reporting
relationships, and Social Security numbers (SSNs). The setup creates two local
end users in Oracle Database and assigns data roles that determine what each
user can read:

| Local end user | Person | Data roles | Available data |
| --- | --- | --- | --- |
| `ebaker` | Emma Baker, an employee reporting to Marvin Anderson | `EMPLOYEE_ROLE` | Her own employee record, including her SSN. |
| `manderson` | Marvin Anderson, manager of Emma Baker and Taylor Mills | `EMPLOYEE_ROLE`, `MANAGER_ROLE` | His own record, including his SSN, and his direct reports' records with their SSNs masked. |

`EMPLOYEE_ROLE` grants access to the user's own record. `MANAGER_ROLE` adds
access to direct reports while excluding their SSNs. Other employee records
remain hidden from these users.

The application connects using the `HR_POOL` database account. It sets
an end-user security context on the connection for each local end user and runs
the same query. Oracle Database applies the data grants and returns only the
rows and values that user can access.

> **Note:** This is an example configuration. For production requirements and
> more complex Deep Data Security scenarios, refer to the [Oracle Deep Data
> Security documentation](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/index.html).

## Prerequisites

- An Autonomous AI Database that supports Deep Data Security and mTLS.
- An OCI IAM identity domain with database and application confidential apps.
- Database administration access for the OCI IAM, data role, and data grant
  configuration.

## 1. Complete the OCI and database setup

Complete the following steps in [setup](SETUP.md).

1. Register the database in OCI IAM.
2. Register the application in OCI IAM.
3. Configure OCI IAM external authentication on Autonomous Database.
4. Create the example accounts, local end users, data roles, and data grants.
5. Obtain a database-access token.

## 2. Set the environment variables

Set the following variables before running the example.

| Variable | Value |
| --- | --- |
| `DDS_CONNECT_DESCRIPTOR` | The database `tcps://` connect descriptor with the wallet location. |
| `DDS_DB_USER` | The example database account, `HR_POOL`. |
| `DDS_DB_PASSWORD` | The password for `HR_POOL`. |
| `DDS_DATABASE_TOKEN_FILE` | Path to the JSON database-access token response file. |
| `ORACLE_GO_WALLET_PASSWORD` | The wallet password. |

```sh
export DDS_CONNECT_DESCRIPTOR='tcps://<database-host>:<port>/<service-name>?wallet_location="/path/to/wallet"'
export DDS_DB_USER='HR_POOL'
export DDS_DB_PASSWORD='<HR_POOL_PASSWORD>'
export DDS_DATABASE_TOKEN_FILE='/path/to/database-token.json'
export ORACLE_GO_WALLET_PASSWORD='<WALLET_PASSWORD>'
```

## 3. Run the example

Run the following command from the repository root.

```sh
go run ./examples/deep_data_security
```

## What the example does

1. Opens a dedicated connection as `HR_POOL`.
2. Sets an end-user security context for `ebaker` and runs the following query:

   ```sql
   SELECT *
   FROM hr_app.employees
   ORDER BY employee_id;
   ```

3. Sets an end-user security context for `manderson` and runs the same query.
4. Prints the rows returned under each end-user security context.

## Example output

```text
ebaker can access:
  Emma Baker, SSN: 000-00-0400
manderson can access:
  Marvin Anderson, SSN: 000-00-0200
  Emma Baker, SSN: masked
  Taylor Mills, SSN: masked
```

`ebaker` receives only the row granted to her data role. `manderson` receives
his own row and the rows of direct reports. The manager data grant excludes the
`ssn` column for those reports, so the driver receives SQL `NULL` and prints
`masked`.

## Further reading

- [Deep Data Security guide](../../documentation/deep_data_security.md)
- [Oracle Deep Data Security Guide](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/index.html)
