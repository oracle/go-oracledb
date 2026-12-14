# Deep Data Security provider example

This example registers an `EndUserSecurityContextProvider` on an Oracle
connector. Both queries use the same dedicated connection as in the
[previous example](../README.md). Each query passes a different locally managed
end user through its Go context, and the provider supplies the corresponding end-user security context.

## 1. Set up OCI IAM and the database

Follow the [Deep Data Security setup](../SETUP.md) to configure Autonomous AI
Database and create the sample users and data grants. Use the OAuth client ID
and secret of the confidential application registered in step 2, along with
the database scope from step 1. The pool signs in with the `HR_POOL` username
and password.

## 2. Set the environment variables

```sh
export DDS_CONNECT_DESCRIPTOR='tcps://<database-host>:<port>/<service-name>?wallet_location="/path/to/wallet"'
export DDS_DB_USER='HR_POOL'
export DDS_DB_PASSWORD='<HR_POOL_PASSWORD>'
export DDS_OCI_DOMAIN_URL='https://<identity-domain-host>'
export DDS_OCI_CLIENT_ID='<application-client-id>'
export DDS_OCI_CLIENT_SECRET='<application-client-secret>'
export DDS_OCI_DATABASE_SCOPE='<full-database-scope>'
```

Set `ORACLE_GO_WALLET_PASSWORD` if the wallet key is encrypted. The provider
requests an OAuth 2.0 database access token on the first query using the OCI
IAM client credentials grant. It caches the token and requests a replacement
on the next operation when the token is close to expiring. See
[OCI IAM token acquisition](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/validate-oci-iam-configuration.html).

## 3. Run the example

From the repository root:

```sh
go run ./examples/deep_data_security/provider
```

## Example output

```text
ebaker can access:
  Emma Baker, SSN: 000-00-0400
manderson can access:
  Marvin Anderson, SSN: 000-00-0200
  Emma Baker, SSN: masked
  Taylor Mills, SSN: masked
```

The database returns SQL `NULL` for SSNs the requesting user cannot see. In an
application, take the end-user name from the authenticated request before
passing it to `QueryContext`. The sample uses the two users created by the setup.

See the [driver guide](../../../documentation/deep_data_security.md#supply-the-context-through-a-provider)
for details on when the driver calls the provider.
