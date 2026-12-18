# Set up OCI IAM and Autonomous Database

This guide prepares OCI IAM, Autonomous AI Database, the sample data, and a
database-access token for both Deep Data Security examples. Complete the sections
in order; later steps use values saved in earlier sections.

> **Note:** This is an example configuration. For production requirements and
> more complex Deep Data Security scenarios, refer to the Oracle documentation
> listed under References.

## 1. Register the database in OCI IAM

1. Sign in to the OCI Console. Search for `domain`, open **Domains**, and choose your identity domain.
2. Copy **Domain URL** from the domain's details.
3. Open **Integrated applications → Add application**. Select **Confidential Application**, then **Launch workflow**.
4. Enter `OracleDB` and an application URL, then click **Submit**.
5. Open **OAuth configuration** and enable the resource-server configuration.
6. Set **Primary audience** to `OracleDB`. Enable **Add scopes**, click **Add**, and enter:

   | Field | Value |
   | --- | --- |
   | Scope | `DB_ACCESS_SCOPE` |
   | Display name | `DB Access` |
   | Description | `Access the database` |

7. Enable the client configuration and select the client-credentials grant under authorization.
8. Save the configuration, then choose **Actions → Activate**.
9. Record the application identifier from its details and the client identifier and secret from its OAuth settings. These belong to `OracleDB` and are used in section 3.

## 2. Register the application in OCI IAM

1. In the same domain, open **Integrated applications → Add application**. Select **Confidential Application**, then **Launch workflow**.
2. Enter `exampleApp`. Enable **Enforce grants as authorization**, then click **Submit**.
3. Open **OAuth configuration** and enable the client configuration. Under **Allowed grant types**, select **Client credentials**.
4. Enable **Add resources**, click **Add scope**, expand `OracleDB`, and select `OracleDBDB_ACCESS_SCOPE`.
5. Submit the configuration, then choose **Actions → Activate**.
6. Record the client identifier and secret from the general information in the OAuth settings. These belong to `exampleApp` and are used in section 5.

The sample uses locally managed end users, so these steps configure only the
application's database-access token flow.

## 3. Configure Autonomous Database

1. In the OCI Console, open an Autonomous AI Database that supports Deep Data Security and mTLS.
2. Click **Database connection**. Set **Wallet type** to **Instance wallet**, then click **Download wallet**.
3. Enter and confirm a wallet password, then click **Download**. Extract the ZIP file and record its directory and password.
4. On the connection page, copy the mTLS connection string for your service. Record the host, port, and service name for section 6.
5. Connect to the database as `ADMIN`. Replace the placeholders below with the `OracleDB` application identifier and domain URL from section 1, then run:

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

6. Still connected as `ADMIN`, replace the placeholders with the `OracleDB` client identifier and secret from section 1, then run:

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

1. Connect as `ADMIN`. Choose passwords for `HR_POOL` and `HR_APP`, replace the placeholders, and run:

   ```sql
   CREATE USER HR_POOL IDENTIFIED BY <HR_POOL_PASSWORD>;
   GRANT CREATE SESSION, CREATE END USER SECURITY CONTEXT TO HR_POOL;

   CREATE USER HR_APP IDENTIFIED BY <HR_APP_PASSWORD>;
   GRANT CREATE SESSION, CREATE TABLE, CREATE DATA GRANT TO HR_APP;
   ALTER USER HR_APP QUOTA 10M ON DATA;
   ```

2. Still connected as `ADMIN`, run:

   ```sql
   CREATE END USER ebaker;
   CREATE END USER manderson;
   ```

3. Still connected as `ADMIN`, grant the employee role to both users and the manager role to `manderson`:

   ```sql
   CREATE DATA ROLE EMPLOYEE_ROLE;
   CREATE DATA ROLE MANAGER_ROLE;

   GRANT DATA ROLE EMPLOYEE_ROLE TO ebaker;
   GRANT DATA ROLE EMPLOYEE_ROLE TO manderson;
   GRANT DATA ROLE MANAGER_ROLE TO manderson;
   ```

4. Connect as `HR_APP` using the password chosen above, then run:

   ```sql
   CREATE TABLE EMPLOYEES (
       employee_id NUMBER PRIMARY KEY,
       first_name VARCHAR2(100) NOT NULL,
       last_name VARCHAR2(100) NOT NULL,
       user_name VARCHAR2(256) NOT NULL,
       manager_name VARCHAR2(256),
       ssn VARCHAR2(11) NOT NULL
   );
   ```

5. Still connected as `HR_APP`, run:

   ```sql
   INSERT INTO EMPLOYEES VALUES (100, 'Victoria', 'Williams', 'vwilliams', NULL, '000-00-0100');
   INSERT INTO EMPLOYEES VALUES (200, 'Marvin', 'Anderson', 'manderson', 'vwilliams', '000-00-0200');
   INSERT INTO EMPLOYEES VALUES (300, 'Chris', 'Evans', 'cevans', 'vwilliams', '000-00-0300');
   INSERT INTO EMPLOYEES VALUES (400, 'Emma', 'Baker', 'ebaker', 'manderson', '000-00-0400');
   INSERT INTO EMPLOYEES VALUES (500, 'Taylor', 'Mills', 'tmills', 'manderson', '000-00-0500');
   COMMIT;
   ```

6. Still connected as `HR_APP`, run these grants. The employee grant permits access to the user's own record. The manager grant adds direct reports without their SSNs.

   ```sql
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

1. Use the following values:

   | Placeholder | Value to use |
   | --- | --- |
   | `<identity-domain-host>` | Host from the domain URL saved in section 1, without `https://`. |
   | `<application-client-id>` | `exampleApp` client identifier from section 2. |
   | `<application-client-secret>` | `exampleApp` client secret from section 2. |

   The scope is `OracleDBDB_ACCESS_SCOPE`: the database audience `OracleDB`
   followed by the scope name `DB_ACCESS_SCOPE`.

2. Open a terminal, replace the placeholders, and run:

   ```sh
   curl --silent --show-error --fail-with-body \
     --output database-token.json \
     --user '<application-client-id>:<application-client-secret>' \
     --header 'Content-Type: application/x-www-form-urlencoded' \
     --data-urlencode 'grant_type=client_credentials' \
     --data-urlencode 'scope=OracleDBDB_ACCESS_SCOPE' \
     'https://<identity-domain-host>/oauth2/v1/token'
   ```

3. Curl reports failures in the terminal. If the request fails, correct the reported problem and rerun it before continuing.
4. On success, `database-token.json` contains the JSON token response. Keep the full response; both examples extract `access_token`. Record the file's absolute path for section 6.

## 6. Set the environment

1. Use the values from the preceding sections:

   | Variable | Value to use |
   | --- | --- |
   | `DDS_CONNECT_DESCRIPTOR` | TCPS host, port, service name, and extracted wallet directory from section 3. |
   | `DDS_DB_USER` | `HR_POOL`. |
   | `DDS_DB_PASSWORD` | Password assigned to `HR_POOL` in section 4. |
   | `DDS_DATABASE_TOKEN_FILE` | Absolute path to `database-token.json` from section 5. |
   | `ORACLE_GO_WALLET_PASSWORD` | Wallet password chosen in section 3. |

2. Replace the placeholders and paths, then run these commands in the terminal you will use for the example:

   ```sh
   export DDS_CONNECT_DESCRIPTOR='tcps://<database-host>:<port>/<service-name>?wallet_location="/path/to/wallet"'
   export DDS_DB_USER='HR_POOL'
   export DDS_DB_PASSWORD='<HR_POOL_PASSWORD>'
   export DDS_DATABASE_TOKEN_FILE='/path/to/database-token.json'
   export ORACLE_GO_WALLET_PASSWORD='<WALLET_PASSWORD>'
   ```

3. Follow the run command in the main example README or the provider example README using the same terminal.

## References

- [Oracle Deep Data Security documentation](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/index.html)
- [Register the Database in OCI IAM](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/register-database-oci-iam.html)
- [Register the Application in OCI IAM](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/register-application-oci-iam.html)
- [Configure Database–IAM Integration](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/configure-database-iam-integration.html)
- [Download the Autonomous Database Client Wallet](https://docs.oracle.com/en-us/iaas/autonomous-database-serverless/doc/connect-download-wallet.html)
- [Validate the OCI IAM Configuration](https://docs.oracle.com/en/database/oracle/oracle-database/26/ddscg/validate-oci-iam-configuration.html)
