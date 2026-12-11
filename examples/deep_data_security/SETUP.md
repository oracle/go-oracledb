# Set up OCI IAM and Autonomous Database

This OCI-based example obtains a database-access token from OCI IAM and sets a
locally managed end-user security context on an Autonomous AI Database
connection.

> **Note:** This is an example configuration. For production requirements and
> more complex Deep Data Security scenarios, refer to the [Oracle Deep Data
> Security documentation](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/index.html).

## 1. Register the database in OCI IAM

In the OCI IAM identity domain, create a confidential application for the
database. Configure it as a resource server with a database scope, then enable
the client credentials grant and authorize the application to request that
scope. Record the application ID, client ID, client secret, domain URL, and
database scope.

See [Register the Database in OCI IAM](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/register-database-oci-iam.html).

## 2. Register the application in OCI IAM

Create a second confidential application for the application that connects to
the database. Enable the client credentials grant and authorize it to request
the database scope. Record its client ID and client secret.

See [Register the Application in OCI IAM](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/register-application-oci-iam.html).

## 3. Configure Autonomous Database

Use an Autonomous AI Database that supports Deep Data Security and mTLS.
Download and extract the client wallet, then record the database's TCPS service
address. Connect as `ADMIN` and configure OCI IAM external authentication.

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

BEGIN
  DBMS_CLOUD.CREATE_CREDENTIAL(
    credential_name => 'OCI_IAM_DOMAIN_DB_CRED$',
    username => '<database-application-client-id>',
    password => '<database-application-client-secret>'
  );
END;
/
```

See [Configure Database–IAM Integration](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/configure-database-iam-integration.html) and [Download the Autonomous Database Client Wallet](https://docs.oracle.com/en-us/iaas/autonomous-database-serverless/doc/connect-download-wallet.html).

## 4. Create the example users and data grants

The example uses the `HR_POOL` database account to connect, then establishes a
context for the locally managed users `ebaker` and `manderson`. `ebaker` can
read her employee record. `manderson` can read his own record and those of his
direct reports, with their SSNs masked.

Connect as `ADMIN` and create the pool account, example schema, local end
users, and data roles.

```sql
CREATE USER HR_POOL IDENTIFIED BY <HR_POOL_PASSWORD>;
GRANT CREATE SESSION, CREATE END USER SECURITY CONTEXT TO HR_POOL;

CREATE USER HR_APP IDENTIFIED BY <HR_APP_PASSWORD>;
GRANT CREATE SESSION, CREATE TABLE, CREATE DATA GRANT TO HR_APP;
ALTER USER HR_APP QUOTA 10M ON DATA;

CREATE END USER ebaker;
CREATE END USER manderson;

CREATE DATA ROLE EMPLOYEE_ROLE;
CREATE DATA ROLE MANAGER_ROLE;

GRANT DATA ROLE EMPLOYEE_ROLE TO ebaker;
GRANT DATA ROLE EMPLOYEE_ROLE TO manderson;
GRANT DATA ROLE MANAGER_ROLE TO manderson;
```

Connect as `HR_APP` and create the example table and data grants.

```sql
CREATE TABLE EMPLOYEES (
    employee_id NUMBER PRIMARY KEY,
    first_name VARCHAR2(100) NOT NULL,
    last_name VARCHAR2(100) NOT NULL,
    user_name VARCHAR2(256) NOT NULL,
    manager_name VARCHAR2(256),
    ssn VARCHAR2(11) NOT NULL
);

INSERT INTO EMPLOYEES VALUES (100, 'Victoria', 'Williams', 'vwilliams', NULL, '000-00-0100');
INSERT INTO EMPLOYEES VALUES (200, 'Marvin', 'Anderson', 'manderson', 'vwilliams', '000-00-0200');
INSERT INTO EMPLOYEES VALUES (300, 'Chris', 'Evans', 'cevans', 'vwilliams', '000-00-0300');
INSERT INTO EMPLOYEES VALUES (400, 'Emma', 'Baker', 'ebaker', 'manderson', '000-00-0400');
INSERT INTO EMPLOYEES VALUES (500, 'Taylor', 'Mills', 'tmills', 'manderson', '000-00-0500');
COMMIT;

CREATE DATA GRANT EMPLOYEE_OWN_RECORD AS SELECT
  ON EMPLOYEES
  WHERE user_name = ORA_END_USER_CONTEXT.username
  TO EMPLOYEE_ROLE;

CREATE DATA GRANT MANAGER_DIRECT_REPORTS AS SELECT (ALL COLUMNS EXCEPT ssn)
  ON EMPLOYEES
  WHERE manager_name = ORA_END_USER_CONTEXT.username
  TO MANAGER_ROLE;
```

## 5. Obtain a database-access token

Obtain a database-access token from OCI IAM with the application client
credentials and the database scope. Save the `access_token` value in a file.

See [Validate the OCI IAM Configuration](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/validate-oci-iam-configuration.html).

## 6. Set the environment

Set all required environment variables before running the example.

| Variable | Value |
| --- | --- |
| `DDS_CONNECT_DESCRIPTOR` | The database `tcps://` connect descriptor with the wallet location. |
| `DDS_DB_USER` | The example database account, `HR_POOL`. |
| `DDS_DB_PASSWORD` | The password for `HR_POOL`. |
| `DDS_DATABASE_TOKEN_FILE` | Path to the database-access token file. |
| `ORACLE_GO_WALLET_PASSWORD` | The wallet password, when the wallet key is encrypted. |

```sh
export DDS_CONNECT_DESCRIPTOR='tcps://<database-host>:<port>/<service-name>?wallet_location="/path/to/wallet"'
export DDS_DB_USER='HR_POOL'
export DDS_DB_PASSWORD='<HR_POOL_PASSWORD>'
export DDS_DATABASE_TOKEN_FILE='/path/to/database-access-token'
```
