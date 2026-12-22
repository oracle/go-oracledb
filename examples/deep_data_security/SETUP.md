# Set up OCI IAM and Autonomous Database

This guide prepares OCI IAM, Autonomous AI Database, the sample data, and a
database-access token for both Deep Data Security examples. Complete the sections
in order; later steps use values saved in earlier sections.

> **Note:** This is an example configuration. For production requirements and
> more complex Deep Data Security scenarios, refer to the Oracle documentation
> listed under References.

## 1. Register the database in OCI IAM

1. Sign in to the OCI Console. Search for `domain`, open **Domains**, and choose your identity domain.
2. Save the **Domain URL** from the domain's details for use in sections 3 and 5.
3. Open **Integrated applications → Add application**. Select **Confidential Application**, then **Launch workflow**.
4. Name the application, e.g., `OracleDB`, then click **Submit**.
5. Open **OAuth configuration** and enable the resource-server configuration.
6. Choose a **Primary audience**, e.g., `OracleDB`. Enable **Add scopes**, click **Add**, and configure a scope, for example:

   | Field | Example value |
   | --- | --- |
   | Scope | `DB_ACCESS_SCOPE` |
   | Display name | `DB Access` |
   | Description | `Access the database` |

7. Enable the client configuration and select the client-credentials grant under authorization.
8. Save the configuration, then activate the application from **Actions → Activate**.
9. Record the application identifier from its details and the client ID and secret from its OAuth settings. These belong to the database application (`OracleDB` in this example) and are used in section 3.

## 2. Register the application in OCI IAM

1. In the same domain, open **Integrated applications → Add application**. Select **Confidential Application**, then **Launch workflow**.
2. Name the application, e.g., `exampleApp`, then click **Submit**.
3. Open **OAuth configuration** and enable the client configuration. Under **Allowed grant types**, select **Client credentials**.
4. Enable **Add resources**, click **Add scope**, expand the database application (`OracleDB` in this example), and select its database-access scope (`OracleDBDB_ACCESS_SCOPE` in this example).
5. Submit the configuration, then activate the application from **Actions → Activate**.
6. Record the client identifier and secret from the general information in the OAuth settings. These belong to the client application (`exampleApp` in this example) and are used in section 5.

## 3. Configure Autonomous Database

1. For an Autonomous AI Database that supports Deep Data Security, download and extract its instance wallet, then save the wallet directory and password for section 6.
2. Save the host, port, and service name for section 6.
3. Connect to the database as `ADMIN`.
4. Replace the placeholders below with the database application identifier and domain URL from section 1, then run:

   ```sql
   BEGIN
     DBMS_CLOUD_ADMIN.ENABLE_EXTERNAL_AUTHENTICATION(
       type => 'OCI_IAM',
       params => JSON_OBJECT(
         'app_id' VALUE '<database-application-id>',
         'domain_url' VALUE '<identity-domain-url>'
       )
     );
   END;
   /
   ```

5. Still connected as `ADMIN`, replace the placeholders with the database application's client identifier and secret from section 1, then run:

   ```sql
   BEGIN
     DBMS_CLOUD.CREATE_CREDENTIAL(
       credential_name => 'OCI_IAM_DOMAIN_DB_CRED$',
       username => '<database-application-client-id>',
       password => '<database-application-client-secret>'
     );
   END;
   /
   ```

## 4. Create the example users and data grants

Complete every step in this section as `ADMIN`.

1. Create a connection-pool user, e.g., `HR_POOL`, and a schema owner without database authentication, e.g., `HR_APP`. The commands below use these example names.

   ```sql
   CREATE USER HR_POOL IDENTIFIED BY <HR_POOL_PASSWORD>;
   GRANT CREATE SESSION, CREATE END USER SECURITY CONTEXT TO HR_POOL;

   CREATE USER HR_APP NO AUTHENTICATION;
   ALTER USER HR_APP QUOTA 10M ON DATA;
   ```

2. Create local end users, e.g., `ebaker` and `manderson`:

   ```sql
   CREATE END USER "ebaker";
   CREATE END USER "manderson";
   ```

3. Create data roles, e.g., `EMPLOYEE_ROLE` and `MANAGER_ROLE`. Grant the employee role to both users and the manager role to `manderson`:

   ```sql
   CREATE DATA ROLE EMPLOYEE_ROLE;
   CREATE DATA ROLE MANAGER_ROLE;

   GRANT DATA ROLE EMPLOYEE_ROLE TO "ebaker";
   GRANT DATA ROLE EMPLOYEE_ROLE TO "manderson";
   GRANT DATA ROLE MANAGER_ROLE TO "manderson";
   ```

4. Create the employee table in the schema owner's schema:

   ```sql
   CREATE TABLE HR_APP.EMPLOYEES (
       employee_id NUMBER PRIMARY KEY,
       first_name VARCHAR2(100) NOT NULL,
       last_name VARCHAR2(100) NOT NULL,
       user_name VARCHAR2(256) NOT NULL,
       manager_name VARCHAR2(256),
       ssn VARCHAR2(11) NOT NULL
   );
   ```

5. Populate the table:

   ```sql
   INSERT INTO HR_APP.EMPLOYEES VALUES (100, 'Victoria', 'Williams', 'vwilliams', NULL, '000-00-0100');
   INSERT INTO HR_APP.EMPLOYEES VALUES (200, 'Marvin', 'Anderson', 'manderson', 'vwilliams', '000-00-0200');
   INSERT INTO HR_APP.EMPLOYEES VALUES (300, 'Chris', 'Evans', 'cevans', 'vwilliams', '000-00-0300');
   INSERT INTO HR_APP.EMPLOYEES VALUES (400, 'Emma', 'Baker', 'ebaker', 'manderson', '000-00-0400');
   INSERT INTO HR_APP.EMPLOYEES VALUES (500, 'Taylor', 'Mills', 'tmills', 'manderson', '000-00-0500');
   COMMIT;
   ```

6. Create the data grants below. The employee grant permits access to the user's own record. The manager grant adds direct reports without their SSNs.

   ```sql
   CREATE DATA GRANT HR_APP.EMPLOYEE_OWN_RECORD AS SELECT
     ON HR_APP.EMPLOYEES
     WHERE user_name = ORA_END_USER_CONTEXT.username
     TO EMPLOYEE_ROLE;

   CREATE DATA GRANT HR_APP.MANAGER_DIRECT_REPORTS AS SELECT (ALL COLUMNS EXCEPT ssn)
     ON HR_APP.EMPLOYEES
     WHERE manager_name = ORA_END_USER_CONTEXT.username
     TO MANAGER_ROLE;
   ```

## 5. Obtain a database-access token

1. Use the following values:

   | Placeholder | Value to use |
   | --- | --- |
   | `<identity-domain-host>` | Host from the domain URL saved in section 1. |
   | `<application-client-id>` | Client application identifier from section 2. |
   | `<application-client-secret>` | Client application secret from section 2. |
   | `<database-access-scope>` | Database-access scope from section 1, e.g., `OracleDBDB_ACCESS_SCOPE`. |

   With the example values above, the scope is the database audience `OracleDB`
   followed by the scope name `DB_ACCESS_SCOPE`.

2. Open a terminal, replace the placeholders, and run:

   ```sh
   curl --silent --show-error --fail-with-body \
     --output database-token.json \
     --user '<application-client-id>:<application-client-secret>' \
     --header 'Content-Type: application/x-www-form-urlencoded' \
     --data-urlencode 'grant_type=client_credentials' \
     --data-urlencode 'scope=<database-access-scope>' \
     'https://<identity-domain-host>/oauth2/v1/token'
   ```

3. On success, `database-token.json` contains the JSON token response. Keep the full response; both examples extract `access_token`. Record the file's path for section 6.

## 6. Set the environment

Make sure the following environment variables are available before running an example:

| Variable | Value to use |
| --- | --- |
| `DDS_CONNECT_DESCRIPTOR` | TCPS host, port, service name, and extracted wallet directory from section 3. |
| `DDS_DB_USER` | Connection-pool user, e.g., `HR_POOL`. |
| `DDS_DB_PASSWORD` | Password assigned to the connection-pool user in section 4. |
| `DDS_DATABASE_TOKEN_FILE` | Path to `database-token.json` from section 5. |
| `ORACLE_GO_WALLET_PASSWORD` | Wallet password chosen in section 3. |

For example, replace the placeholders and export the variables in your terminal:

```sh
export DDS_CONNECT_DESCRIPTOR='tcps://<database-host>:<port>/<service-name>?wallet_location="/path/to/wallet"'
export DDS_DB_USER='HR_POOL'
export DDS_DB_PASSWORD='<HR_POOL_PASSWORD>'
export DDS_DATABASE_TOKEN_FILE='/path/to/database-token.json'
export ORACLE_GO_WALLET_PASSWORD='<WALLET_PASSWORD>'
```

See the [main example README](README.md) or [provider example README](provider/README.md) for run instructions.

## References

- [Oracle Deep Data Security documentation](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/index.html)
- [Register the Database in OCI IAM](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/register-database-oci-iam.html)
- [Register the Application in OCI IAM](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/register-application-oci-iam.html)
- [Configure Database–IAM Integration](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/configure-database-iam-integration.html)
- [Download the Autonomous Database Client Wallet](https://docs.oracle.com/en-us/iaas/autonomous-database-serverless/doc/connect-download-wallet.html)
- [Validate the OCI IAM Configuration](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/validate-oci-iam-configuration.html)
