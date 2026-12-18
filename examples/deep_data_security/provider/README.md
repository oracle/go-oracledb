# Deep Data Security provider example

This example uses the same database setup, local end users, data roles, and
expected results as the [connection example](../README.md).

It registers an `EndUserSecurityContextProvider` on the connector before opening
connections. Each query passes the local end-user name through its Go
`context.Context`. The provider combines that name with the database-access
token extracted from the saved JSON response to supply the end-user security context.

See the [Deep Data Security guide](../../../documentation/deep_data_security.md#supply-the-context-through-a-provider)
for more details about using a provider.
