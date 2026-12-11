# Azure AD token authentication example

This directory contains a runnable Go sample that connects to Oracle Database using a Microsoft Entra ID (formerly Azure AD) access token from the Azure SDK for Go.

## 1. Prerequisites

You need:

- an Oracle Database configured for Microsoft Entra ID authentication
- an Entra ID tenant and an application registration representing the database
- a client application, user, or managed identity that is allowed to access the database application
- an Oracle global user or role mapped to the Entra identity or app role
- a TCPS connect descriptor for the target database
- Go 1.26.9 or later

## 2. Configure Microsoft Entra ID

Register the Oracle Database as an application in Microsoft Entra ID and save its application (client) ID, directory (tenant) ID, and Application ID URI. Under **Expose an API**, add a database-connect scope such as `session:scope:connect`. For a v2 token request, the sample can use the resulting `<application-id-uri>/.default` scope; for a delegated scope request, use `<application-id-uri>/session:scope:connect`.

Register the client application separately and grant it the database delegated scope or the required application role. Grant admin consent when required. The sample uses the Azure SDK's `DefaultAzureCredential`, so it can authenticate with a local Azure CLI login, environment-based service-principal credentials (`AZURE_TENANT_ID`, `AZURE_CLIENT_ID`, and `AZURE_CLIENT_SECRET`), workload identity, or managed identity. See the [Azure Identity documentation](https://pkg.go.dev/github.com/Azure/azure-sdk-for-go/sdk/azidentity) for credential-specific setup.

## 3. Configure Oracle Database

Configure the database to use `AZURE_AD` and provide the database application's tenant ID, client ID, and Application ID URI. On Autonomous Database, an administrator can enable the provider with:

```sql
BEGIN
  DBMS_CLOUD_ADMIN.ENABLE_EXTERNAL_AUTHENTICATION(
    type   => 'AZURE_AD',
    params => JSON_OBJECT(
      'tenant_id'          VALUE '<TENANT_ID>',
      'application_id'     VALUE '<DATABASE_APP_ID>',
      'application_id_uri' VALUE '<DATABASE_APP_ID_URI>'
    )
  );
END;
/
```

For other Oracle Database deployments, configure the equivalent `IDENTITY_PROVIDER_TYPE=AZURE_AD` and `IDENTITY_PROVIDER_CONFIG` settings. Then map the Entra user, group, or application role to a global schema or role and grant it `CREATE SESSION`. Do not use a generic Azure access token: the token scope must identify the registered Oracle Database application, and the connection must use TCPS.

## 4. Set environment variables

The sample reads:

- `ORACLE_GO_AZURE_CONNECT_DESCRIPTOR`: the TCPS connect descriptor for the target database
- `ORACLE_GO_AZURE_DB_SCOPE`: the exact Entra database scope, such as `<DATABASE_APP_ID_URI>/.default` or `<DATABASE_APP_ID_URI>/session:scope:connect`

For local development with Azure CLI authentication:

```bash
az login
export ORACLE_GO_AZURE_CONNECT_DESCRIPTOR="(description=(address=(protocol=tcps)(port=1522)(host=<db-host>))(connect_data=(service_name=<service-name>))(security=(ssl_server_dn_match=yes)))"
export ORACLE_GO_AZURE_DB_SCOPE="<DATABASE_APP_ID_URI>/.default"
```

## 5. Run the sample

Run it from this directory so its local module replacements resolve the driver and provider modules:

```bash
cd examples/token_authentication/azure_provider
go run .
```

If the connection succeeds, the sample prints the connected database identity from `SYS_CONTEXT`.

## References

- [Oracle Database Microsoft Entra ID integration](https://docs.oracle.com/en/database/oracle/oracle-database/26/dbseg/configuring-oracle-database-microsoft-entra-id-integration.html)
- [Register the database in Microsoft Entra ID](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/register-database-microsoft-entra-id.html)
- [Configure the database for Microsoft Entra ID](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/configure-database-iam-integration.html)
- [Azure Identity library for Go](https://pkg.go.dev/github.com/Azure/azure-sdk-for-go/sdk/azidentity)
