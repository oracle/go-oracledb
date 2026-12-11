# Azure AD token provider

This module obtains Microsoft Entra ID (formerly Azure AD) database access tokens using the Azure SDK for Go. It is standalone: it has no dependency on a particular `go-oracledb` release and satisfies the driver's token-provider interface structurally.

## Configuration

Set `Config.Scopes` to the database application's Microsoft Entra ID scope. For a v2 database application this is commonly `<application-id-uri>/.default`; use the exact scope configured for the database registration. The provider does not guess the database audience.

If `Config.Credential` is nil, `New` creates an Azure SDK `DefaultAzureCredential`. To select a specific Azure authentication flow, construct any Azure SDK credential implementing `azcore.TokenCredential` and pass it in. The credential can be a managed identity, workload identity, service principal, interactive credential, or another Azure SDK credential.

`RefreshBeforeExpiry` controls how early the provider replaces a cached token. Zero uses the default five-minute window; negative values are rejected.

## Oracle Database configuration

Before using this provider, register the Oracle Database as an application in Microsoft Entra ID, configure its Application ID URI, and expose a database-connect scope such as `session:scope:connect`; register the client application separately and grant it the delegated scope or database app roles it needs. Configure the database to use `AZURE_AD` as its identity provider with the Entra tenant ID, database application ID, and Application ID URI, then map the Entra users, groups, or application roles to global database schemas or roles. For Autonomous Database, this is commonly done with `DBMS_CLOUD_ADMIN.ENABLE_EXTERNAL_AUTHENTICATION`; for other Oracle Database deployments, use the corresponding `IDENTITY_PROVIDER_TYPE` and `IDENTITY_PROVIDER_CONFIG` settings. Set `Config.Scopes` to the exact database scope (for example, `<application-id-uri>/session:scope:connect` or the v2 `<application-id-uri>/.default` form) and use a TCPS connection. See Oracle's [Microsoft Entra ID integration guide](https://docs.oracle.com/en/database/oracle/oracle-database/26/dbseg/configuring-oracle-database-microsoft-entra-id-integration.html) for the database-specific steps.

## Connector usage

```go
provider, err := azure.New(azure.Config{
    Scopes: []string{databaseApplicationIDURI + "/.default"},
    RefreshBeforeExpiry: 2 * time.Minute, // optional; zero uses five minutes
})
if err != nil {
    return err
}

connector, err := oracle.NewOracleConnector(driverConfig)
if err != nil {
    return err
}
registrar, ok := connector.(providers.ProviderRegistrar)
if !ok {
    return fmt.Errorf("connector does not support runtime providers")
}
registrar.RegisterProvider(provider)
db := sql.OpenDB(connector)
```

For an explicitly selected Azure SDK credential:

```go
credential, err := azidentity.NewDefaultAzureCredential(nil)
if err != nil {
    return err
}
provider, err := azure.New(azure.Config{
    Credential: credential,
    Scopes:     []string{databaseApplicationIDURI + "/.default"},
})
```

The provider caches the token returned by Azure until it enters the refresh window, is safe for concurrent use, honors context cancellation, and never logs token contents.
