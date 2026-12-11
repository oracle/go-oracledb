# Deep Data Security example

This OCI-based example demonstrates how Oracle Deep Data Security applies
database authorization to locally managed end users. The connection uses
`HR_POOL`, then sets an end-user security context for `ebaker` and
`manderson` before running the same query for each user.

The example defines two data roles, `EMPLOYEE_ROLE` and `MANAGER_ROLE`.
`ebaker` is Emma Baker, an employee assigned `EMPLOYEE_ROLE`. `manderson` is
Marvin Anderson, her manager, assigned both data roles.

The data grants target these data roles. `EMPLOYEE_ROLE` grants access to an
employee's own record. `MANAGER_ROLE` adds direct reports with their Social
Security numbers masked. This shows how Deep Data Security protects data even
when queries run through a shared database account.

> **Note:** This is an example configuration. For production requirements and
> more complex Deep Data Security scenarios, refer to the [Oracle Deep Data
> Security documentation](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/index.html).

## Prerequisites

- An Autonomous AI Database that supports Deep Data Security and mTLS.
- An OCI IAM identity domain with database and application confidential apps.
- Database administration access for the OCI IAM, data role, and data grant
  configuration.

## 1. Complete the OCI and database setup

Complete the following steps in [SETUP.md](SETUP.md).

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
| `DDS_DATABASE_TOKEN_FILE` | Path to the OCI IAM database-access token file. |
| `ORACLE_GO_WALLET_PASSWORD` | The wallet password, when the wallet key is encrypted. |

```sh
export DDS_CONNECT_DESCRIPTOR='tcps://<database-host>:<port>/<service-name>?wallet_location="/path/to/wallet"'
export DDS_DB_USER='HR_POOL'
export DDS_DB_PASSWORD='<HR_POOL_PASSWORD>'
export DDS_DATABASE_TOKEN_FILE='/path/to/database-access-token'
```

## 3. Run the example

Run the following command from the repository root.

```sh
go run ./examples/deep_data_security
```

## What the example does

1. Opens a dedicated connection as `HR_POOL`.
2. Sets an end-user security context for `ebaker` and runs the employee query.
3. Replaces the context with `manderson` and runs the same query.
4. Prints the rows and sensitive values returned under each context.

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
