# Deep Data Security

Oracle Deep Data Security (Deep Sec) is a database-enforced data authorization framework. It enables application developers and security architects to define and enforce application-level security requirements directly at the database layer.

As a comprehensive, data-centric authorization platform, Deep Sec addresses the security needs of modern applications, including enterprise software, analytics, and agentic AI systems. It enforces fine-grained access control at the row, column, and cell levels, limiting users strictly to the data they are authorized to access. By securing data at its source, Deep Sec provides a unified security architecture across application and database tiers, protecting all access paths to sensitive data.

The Oracle Database Driver for Go supports Oracle Deep Data Security through two APIs: set the end-user security context on a dedicated connection or supply it through a provider.

## Set the context on a connection

The connection-based API lets an application establish an end-user security context for a dedicated `*sql.Conn`, which Oracle AI Database uses for subsequent SQL operations until the application replaces or clears the context.

### Create the context

An end-user security context contains the identity and authorization details that Oracle AI Database uses to authorize database operations. The `EndUserSecurityContext` type in the `oracle` package represents this context for IAM-managed identities and users managed locally in Oracle Database.

The following table describes the fields of `EndUserSecurityContext`.

| Field | Go type | Description | Required or optional |
| --- | --- | --- | --- |
| `DatabaseAccessToken` | `string` | The token that authorizes the application to access Oracle Database. | Required |
| `EndUserToken` | `string` | The access token issued by an identity and access management (IAM) system. | Optional |
| `NamedUser` | `NamedEndUser` | Identifies a locally managed end user by username. | Optional |
| `DataRoles` | `[]string` | Additional data roles to request. | Optional |
| `Attributes` | `map[string]json.JSONObject` | Application-defined attribute values for an `END USER CONTEXT`. Keys use the `schema.context_name` form, and values conform to the context's JSON schema. | Optional |

The `NamedUser` field is a `NamedEndUser` value with the following fields.

| Field | Go type | Description | Required or optional |
| --- | --- | --- | --- |
| `Username` | `string` | The name of the locally managed end user created in the database. | Required |
| `LookupKey` | `string` | A key associated with the end-user security context. | Optional |

The following examples show the identity forms supported by an end-user security context.

An end-user security context can be created by supplying only `DatabaseAccessToken`. This token, obtained from IAM, authorizes the application to access Oracle AI Database. When an end-user token is omitted, Oracle AI Database also uses the database-access token for authentication and authorization.

```go
secCtx := oracle.EndUserSecurityContext{
	DatabaseAccessToken: databaseToken,
}
```

An IAM-managed end user can be identified with `EndUserToken` and a database-access token.

```go
secCtx := oracle.EndUserSecurityContext{
	DatabaseAccessToken: databaseToken,
	EndUserToken:        endUserToken,
}
```

For a locally managed end user, `NamedUser` provides the username.

```go
secCtx := oracle.EndUserSecurityContext{
	DatabaseAccessToken: databaseToken,
	NamedUser: oracle.NamedEndUser{
		Username:  username,
	},
}
```

### Use the context

An end-user security context can be set on a dedicated `*sql.Conn` by creating its Oracle connection wrapper with `oracle.NewConnectionWrapper` and calling `SetEndUserSecurityContext`. `ClearEndUserSecurityContext` clears the selected context.

```go
// wrapping the connection
oraConn, err := oracle.NewConnectionWrapper(conn)
if err != nil {
	return err
}

// setting the end-user security context
if err := oraConn.SetEndUserSecurityContext(secCtx); err != nil {
	return err
}

// clear the selected context
defer oraConn.ClearEndUserSecurityContext()
```

The context applies to statements executed through `conn` and to statements in a transaction started on that connection. When a token expires, the application has to refresh the context.

## Supply the context through a provider

An `EndUserSecurityContextProvider` can supply an end-user security context for database operations. To configure the provider, register it with an Oracle connector.
The following example shows this registration.

```go
connector, err := oracle.NewOracleConnector(cfg)
if err != nil {
	return err
}

registrar := connector.(providers.ProviderRegistrar)
registrar.RegisterProvider(provider)

db := sql.OpenDB(connector)
defer db.Close()
```

With this connector, the driver obtains an end-user security context from the provider for each database operation. The provider receives the same Go `context.Context` passed to the SQL operation, such as `QueryContext` or `ExecContext`.

## Notes

- Choose one approach per connector: set and clear the end-user security context on a connection, or supply it through a provider. Do not use both approaches with the same connector. Use separate connectors if your application needs both.
- Both approaches require a database service that supports Deep Data Security and a TLS connection.
- When using a provider, register it before opening connections. Do not call `SetEndUserSecurityContext` or `ClearEndUserSecurityContext` on those connections.

## Error codes

| Code | Meaning |
| --- | --- |
| `OGD-00400` | The database service does not support Deep Data Security. |
| `OGD-00401` | The connection does not use TLS. A `TCPS` connection is required. |
| `OGD-00402` | The end-user security context is invalid. Check for a missing database-access token, an expired token, conflicting identity fields, a lookup key without a username, or an invalid attribute object. |
| `OGD-00403` | The connector supplied an end-user security context provider, therefore the Set/Clear API is unavailable. |

## References

- [Oracle Deep Data Security Guide](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/index.html)
- [End-User Security Context](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/end-user-security-context.html)
- [How the Database Server Manages an End-User Security Context](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/how-database-server-manages-end-user-security-context.html)
