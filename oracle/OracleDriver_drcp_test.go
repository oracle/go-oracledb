/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
**
** Subject to the condition set forth below, permission is hereby granted to any
** person obtaining a copy of this software, associated documentation and/or data
** (collectively the "Software"), free of charge and under any and all copyright
** rights in the Software, and any and all patent rights owned or freely
** licensable by each licensor hereunder covering either (i) the unmodified
** Software as contributed to or provided by such licensor, or (ii) the Larger
** Works (as defined below), to deal in both
**
** (a) the Software, and
** (b) any piece of software and/or hardware listed in the lrgrwrks.txt file if
** one is included with the Software (each a "Larger Work" to which the Software
** is contributed by such licensors),
**
** without restriction, including without limitation the rights to copy, create
** derivative works of, display, perform, and distribute the Software and make,
** use, sell, offer for sale, import, export, have made, and have sold the
** Software and the Larger Work(s), and to sublicense the foregoing rights on
** either these or other terms.
**
** This license is subject to the following condition:
** The above copyright notice and either this complete permission notice or at
** a minimum a reference to the UPL must be included in all copies or
** substantial portions of the Software.
**
** THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
** IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
** FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
** AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
** LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
** OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
** SOFTWARE.
 */

package oracle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/common"
	drvCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// ------------------------------------------------------------------------------
// Important requirements:
//   For These tests to work, the schema used must have the following access rights
//     EXECUTE on DBMS_CONNECTION_POOL package
//     SELECT ON SYS.V_$CPOOL_CONN_INFO
// ------------------------------------------------------------------------------

// getDBUsingConfig gets a DB instance using a OracleDriverConfig object.
// The connector is based on OracleDriverConfig
// parameters:
//
//	poolName: DRCP pool name (can be empty)
//	className: DRCP class name (can be empty)
//	purity: DRCP purity to be used
//	config: test config
func getDBUsingConfig(poolName string, className string, purity string, config *TestConfig) (*sql.DB, error) {

	drvConfig := NewOracleDriverConfig()

	drvConfig.Credentials.LogonMode = config.Credentials.LogonMode
	drvConfig.Credentials.User = config.Credentials.Username
	drvConfig.Credentials.Password = config.Credentials.Password

	drvConfig.ConnectionProperties.ServerType = common.ServerTypePooled

	drvConfig.ConnectionProperties.Drcp.ClassName = className
	drvConfig.ConnectionProperties.Drcp.PoolName = poolName
	drvConfig.ConnectionProperties.Drcp.Purity = purity

	drvConfig.ConnectDescriptor = config.GetConnectionDSN()
	connector, err := NewOracleConnector(drvConfig)
	if err != nil {
		return nil, err
	}

	db := sql.OpenDB(connector)
	return db, nil
}

// getDBUsingEZConnect gets a DB instance using a EZconnect DSN.
// The connector is based on OEZconnect DSN.
// parameters:
//
//	poolName: DRCP pool name (can be empty)
//	className: DRCP class name (can be empty)
//	purity: DRCP purity to be used
//	config: test config
func getDBUsingEZConnect(poolName string, className string, purity string, config *TestConfig) (*sql.DB, error) {

	var err error
	var db *sql.DB

	var dsn = fmt.Sprintf("%s/%s@%s://%s:%d/%s:POOLED?",
		config.Credentials.Username,
		config.Credentials.Password,
		config.Database.Protocol,
		config.Database.Host,
		config.Database.Port,
		config.Database.ServiceName)

	var added = false
	if className != "" {
		dsn = dsn + "oracle.go.ConnectionProperties.Drcp.ClassName=" + className
		added = true
	}
	if purity != "" {
		if added {
			dsn = dsn + "&"
		} else {
			added = true
		}
		dsn = dsn + "oracle.go.ConnectionProperties.Drcp.Purity=" + purity
	}
	if poolName != "" {
		if added {
			dsn = dsn + "&"
		} else {
			added = true
		}
		dsn = dsn + "oracle.go.ConnectionProperties.Drcp.PoolName=" + poolName
	}
	if config.Credentials.LogonMode != "" {
		if added {
			dsn = dsn + "&"
		}
		dsn = fmt.Sprintf("%soracle.go.Credentials.logon_mode=%s",
			dsn, config.Credentials.LogonMode)
	}
	db, err = sql.Open("oracledb", dsn)
	db.SetMaxOpenConns(1)
	return db, err
}

// getDBUsingDescriptor gets a DB instance using a TSN connector DSN.
// The connector is based on TSN connector DSN.
// parameters:
//
//	poolName: DRCP pool name (can be empty)
//	className: DRCP class name (can be empty)
//	purity: DRCP purity to be used
//	config: test config
func getDBUsingDescriptor(poolName string, className string, purity string, config *TestConfig) (*sql.DB, error) {
	var err error
	var db *sql.DB
	var dsn = fmt.Sprintf("%s/%s@(DESCRIPTION=(ADDRESS=(PROTOCOL=%s)(HOST=%s)(PORT=%d))(CONNECT_DATA=(SERVICE_NAME=%s)(SERVER=POOLED)",
		config.Credentials.Username,
		config.Credentials.Password,
		config.Database.Protocol,
		config.Database.Host,
		config.Database.Port,
		config.Database.ServiceName)
	if className != "" {
		dsn = fmt.Sprintf("%s(POOL_CONNECTION_CLASS=%s)", dsn, className)
	}
	if purity != "" {
		dsn = fmt.Sprintf("%s(POOL_PURITY=%s)", dsn, purity)
	}
	if poolName != "" {
		dsn = fmt.Sprintf("%s(POOL_NAME=%s)", dsn, poolName)
	}
	dsn = dsn + "))"
	if config.Credentials.LogonMode != "" {
		dsn = fmt.Sprintf("%s?oracle.go.Credentials.logon_mode=%s",
			dsn, config.Credentials.LogonMode)
	}
	db, err = sql.Open("oracledb", dsn)
	db.SetMaxOpenConns(1)
	return db, err
}

// TestDriver_DRCP_Basic executes a trivial SELECT to validate DRCP query flow.
// Expectations: we should be attached and detached accordingly.
func TestDriver_DRCP_Basic(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	dbInfo, err := getRemoteServerDetails()
	if err != nil {
		t.Fatalf("get details of DB failed [%v]", err)
	}
	t.Logf("DB info: %v", dbInfo.String())

	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}

	poolName := TestingConfig.Database.DrcpPoolName
	if len(poolName) == 0 {
		poolName = "SYS_DEFAULT_CONNECTION_POOL"
	}
	t.Logf("Testing Pool name: [%v]", poolName)

	tests := []struct {
		name      string
		cfunc     func(poolName string, className string, purity string, config *TestConfig) (*sql.DB, error)
		className string
	}{
		{
			name:      "using config",
			cfunc:     getDBUsingConfig,
			className: "TestDriverDRCPBasic" + drvCommon.GenRandomString(2),
		},
		{
			name:      "using EZconnect",
			cfunc:     getDBUsingEZConnect,
			className: "TestDriverDRCPBasic" + drvCommon.GenRandomString(2),
		},
		{
			name:      "using descriptor",
			cfunc:     getDBUsingDescriptor,
			className: "TestDriverDRCPBasic" + drvCommon.GenRandomString(2),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, err := tt.cfunc(poolName,
				tt.className, "NEW", TestingConfig)
			if err != nil {
				t.Fatalf("open of DB failed [%v]", err)
			}
			defer func() {
				if err := db.Close(); err != nil {
					t.Errorf("close db: %v", err)
				}
			}()

			db.SetMaxOpenConns(1)
			t.Logf("Grabbing cnx from DB")
			cnx, err := db.Conn(context.Background())
			if err != nil {
				t.Fatalf("get sql connection failed: %v", err)
			}

			rows, err := cnx.QueryContext(context.Background(), "SELECT 1 FROM DUAL")
			if err != nil {
				t.Fatalf("select from DUAL failed: %v", err)
			}
			rows.Close()

			// Checking out a connection from the pool will attach a connection to a DRCP pooled server.
			if !isDrcpAttached(t, tt.className, poolName, "", dbInfo.Version.Major >= 23) {
				t.Fatalf("Should be attached now")
			}

			t.Logf("closing the cnx")
			// that will trigger a detach from DRCP pool
			err = cnx.Close()
			if err != nil {
				t.Fatalf("close of DRCP connection failed: %v", err)
			}
			if !isDrcpDetached(t, tt.className, poolName, "", dbInfo.Version.Major >= 23) {
				t.Fatalf("Should be detached now")
			} else {
				t.Logf("detached from drcp")

			}

			t.Logf("TestDriver_DRCP_Basic Success")
		})
	}

}

// TestDriver_DRCP_ClassAutoGen verifies that class name is optional.
//
//	server uses "<SCHEMA>.SHARED" as class name then
//
// Expectations: DRCP attachment on <SCHEMA>.SHARED should be found
func TestDriver_DRCP_ClassAutoGen(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	poolName := TestingConfig.Database.DrcpPoolName
	if len(poolName) == 0 {
		poolName = "SYS_DEFAULT_CONNECTION_POOL"
	}
	t.Logf("Testing Pool name: [%v]", poolName)

	dbInfo, err := getRemoteServerDetails()
	if err != nil {
		t.Fatalf("get details of DB failed [%v]", err)
	}
	t.Logf("DB info: %v", dbInfo.String())

	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}

	tests := []struct {
		name  string
		cfunc func(poolName string, className string, purity string, config *TestConfig) (*sql.DB, error)
	}{
		{
			name:  "using config",
			cfunc: getDBUsingConfig,
		},
		{
			name:  "using EZconnect",
			cfunc: getDBUsingEZConnect,
		},
		{
			name:  "using descriptor",
			cfunc: getDBUsingDescriptor,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, err := tt.cfunc(poolName, "", "", TestingConfig)
			if err != nil {
				t.Fatalf("open of DB failed [%v]", err)
			}
			defer func() {
				if err := db.Close(); err != nil {
					t.Errorf("close db: %v", err)
				}
			}()

			cnx, err := db.Conn(context.Background())
			if err != nil {
				t.Fatalf("get dedicated sql connection failed: %v", err)
			}
			defer cnx.Close()
			err = cnx.PingContext(context.Background())
			if err != nil {
				t.Fatalf("Can't ping on connection: %v", err)
			}
			if !isDrcpAttached(t, "SHARED", poolName, "", dbInfo.Version.Major >= 23) {
				t.Fatalf("Should be attached now")
			}
		})
	}

}

func isDrcpAttached(t *testing.T, expectedClass string, expectedPool string, expectedPurity string, isAtLeast23 bool) bool {
	t.Helper()
	return checkDrcpAttach(t, expectedClass, expectedPool, expectedPurity, isAtLeast23)
}

func isDrcpDetached(t *testing.T, expectedClass string, expectedPool string, expectedPurity string, isAtLeast23 bool) bool {
	t.Helper()

	// Depending on the version of the remote DB, it seems that DRCP stat views are not immedialty
	// up to date after an attachment or a detachment.
	// We have to loop on this

	var attached bool = false
	for round := range 10 {
		t.Logf("checking detach, round [%v]", round)
		attached = checkDrcpAttach(t, expectedClass, expectedPool, expectedPurity, isAtLeast23)
		if attached {
			time.Sleep(1)
		} else {
			return true
		}
	}
	return false
}

// getRemoteServerDetails fetch remote DB details using a non-privileged, non-DRCP connection

func getRemoteServerDetails() (DBInfo, error) {
	drvConfig := NewOracleDriverConfig()

	drvConfig.Credentials.User = TestingConfig.Credentials.Username
	drvConfig.Credentials.Password = TestingConfig.Credentials.Password
	drvConfig.Credentials.LogonMode = TestingConfig.Credentials.LogonMode
	drvConfig.ConnectDescriptor = TestingConfig.GetConnectionDSN()

	privConnector, err := NewOracleConnector(drvConfig)
	if err != nil {
		return DBInfo{}, fmt.Errorf("create detailes connector failed: %v", err)
	}

	db := sql.OpenDB(privConnector)
	defer db.Close()

	return getRemoteDBDetails(db)
}

// isDrcpAttached checks that a DRCP class is attached
// parameters:
//
//		t: testing
//		db:  DB object to perform priv selection on stat views
//		expectedClass: the DRCP connection class to look for (without prefix)
//		expectedPool: the DRCP pool to look for (if not empty)
//	 expectedPurity: the DRCP purity to look for (if not empty)
//	 Note: this method requires a privileged connection
//
// returns:
//
//	true if attached, false otherwise.
func checkDrcpAttach(t *testing.T, expectedClass string, expectedPool string, expectedPurity string, isAtLeast23 bool) bool {
	t.Helper()

	drvConfig := NewOracleDriverConfig()

	drvConfig.Credentials.User = TestingConfig.Credentials.Username
	drvConfig.Credentials.Password = TestingConfig.Credentials.Password
	drvConfig.Credentials.LogonMode = TestingConfig.Credentials.LogonMode
	drvConfig.ConnectDescriptor = TestingConfig.GetConnectionDSN()

	privConnector, err := NewOracleConnector(drvConfig)
	if err != nil {
		t.Fatalf("create priv connector failed: %v", err)
	}

	privdb := sql.OpenDB(privConnector)
	privdb.SetMaxOpenConns(1)
	defer func() {
		if err := privdb.Close(); err != nil {
			t.Errorf("close privdb: %v", err)
		}
	}()

	// Note: do not work on 19c as pool_name column is not included in v$cpool_conn_info
	//TODO : waiting to have access right on V_$CPOOL_CC_INFO
	//dumpActivePooledConnections(privdb, t)

	t.Logf("isDrcpAttached looking for class=[%q], pool=[%q], purity=[%q], isAtLeast23=[%v]", expectedClass, expectedPool, expectedPurity, isAtLeast23)
	var query string
	//if isAtLeast23 {
	//	query = `SELECT cclass_name, pool_name, purity, connection_status
	//	   FROM v$cpool_conn_info
	//	  WHERE UPPER(cclass_name) LIKE '%.' || UPPER(:1)`
	//} else {
	//	query = `SELECT cclass_name, purity, connection_status
	//	   FROM v$cpool_conn_info
	//	  WHERE UPPER(cclass_name) LIKE '%.' || UPPER(:1)`
	//}
	if isAtLeast23 {
		query = `SELECT cclass_name, pool_name, purity, connection_status FROM v$cpool_conn_info`
	} else {
		query = `SELECT cclass_name, purity, connection_status FROM v$cpool_conn_info`
	}
	//args := []any{expectedClass}

	//rows, err := privdb.QueryContext(context.Background(), query, args...)
	rows, err := privdb.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("query failed: %v", err.Error())
	}
	if rows.Err() != nil && rows.Err().(oracleErrors.SQLError).ErrorCode() == string(oracleErrors.TableOrViewNotFound) {
		// requires "Grant SELECT ON SYS.V_$CPOOL_CONN_INFO"
		t.Skipf("cannot verify DRCP attachment (missing privileges?): %v", rows.Err())
	}
	if errors.Is(sql.ErrNoRows, rows.Err()) {
		t.Logf("DRCP connection class %q was not found in v$cpool_conn_info", expectedClass)
		return false
	}
	defer rows.Close()

	for rows.Next() {
		var attachedClass sql.NullString
		var poolName sql.NullString
		var purity sql.NullString
		var connection_status sql.NullString

		if isAtLeast23 {
			err = rows.Scan(&attachedClass, &poolName, &purity, &connection_status)
		} else {
			err = rows.Scan(&attachedClass, &purity, &connection_status)
		}
		if err != nil {
			t.Fatalf("scan v$cpool_conn_info for attached DRCP class failed: %v", err)
		}
		if isAtLeast23 {
			t.Logf("DRCP conn info class %q , pool %q , purity %q, status %q",
				attachedClass.String, poolName.String, purity.String, connection_status.String)
		} else {
			t.Logf("DRCP conn info class %q , pool N/A , purity %q, status %q",
				attachedClass.String, purity.String, connection_status.String)
		}
		if attachedClass.Valid && !strings.HasSuffix(strings.ToUpper(attachedClass.String),
			strings.ToUpper(expectedClass)) {
			continue
		}
		// TODO : waiting to be grnanted on V_$CPOOL_CC_INFO in the pipeline
		//  once we are granted , drop the use of isAtLeast23 and use JOIN like in dumpActivePooledConnections
		if isAtLeast23 && len(expectedPool) > 0 && poolName.Valid && !strings.EqualFold(poolName.String, expectedPool) {
			continue
		}
		if len(expectedPurity) > 0 && purity.Valid && !strings.EqualFold(purity.String, expectedPurity) {
			continue
		}
		if connection_status.Valid && connection_status.String == "ACTIVE" {
			return true
		}
	}

	return false
}

func dumpActivePooledConnections(privdb *sql.DB, t *testing.T) {
	var attachedClass sql.NullString
	var purity sql.NullString
	var connID sql.NullString
	var userName sql.NullString
	var serviceName sql.NullString
	var connection_status sql.NullString
	var poolName sql.NullString

	allRows, err := privdb.QueryContext(context.Background(),
		`SELECT ci.con_id, ci.username, ci.service,  ci.cclass_name, ci.connection_status, ci.purity,  cc.pool_name 
FROM V_$CPOOL_CONN_INFO ci LEFT JOIN V_$CPOOL_CC_INFO cc ON cc.cclass_name = ci.cclass_name AND cc.con_id = ci.con_id`)
	if err != nil {
		t.Fatalf("select v$cpool_conn_info failed: %v", err.Error())
	}
	defer allRows.Close()
	for allRows.Next() {
		err := allRows.Scan(&connID, &userName, &serviceName, &attachedClass,
			&connection_status, &purity, &poolName)
		if err == nil {
			t.Logf("dumpActivePooledConnections connid=%q, poolName=%q, user=%q, service=%q, class=%q, connection_status=%q, purity=%q",
				connID.String, poolName.String, userName.String, serviceName.String, attachedClass.String,
				connection_status.String, purity.String,
			)
		} else {
			t.Logf("v$cpool_conn_info Scan failed %v", err.Error())
		}

	}
}

// _DRCP_SetupPool setup a DRCP pool
// parameters
//   - poolName the name of the new pool
func _DRCP_SetupPool(t *testing.T, poolName string) error {
	t.Helper()

	drvConfig := NewOracleDriverConfig()

	drvConfig.Credentials.User = TestingConfig.Credentials.Username
	drvConfig.Credentials.Password = TestingConfig.Credentials.Password
	drvConfig.Credentials.LogonMode = TestingConfig.Credentials.LogonMode
	drvConfig.ConnectDescriptor = TestingConfig.GetConnectionDSN()

	privConnector, err := NewOracleConnector(drvConfig)
	if err != nil {
		t.Fatalf("create priv connector failed: %v", err)
	}

	privdb := sql.OpenDB(privConnector)
	defer func() {
		if err := privdb.Close(); err != nil {
			t.Errorf("close privdb: %v", err)
		}
	}()

	_, err = privdb.ExecContext(context.Background(),
		"BEGIN DBMS_CONNECTION_POOL.ADD_POOL(:1); END",
		poolName,
	)
	if err != nil {
		t.Logf("add pool failed: %v", err)
		return err
	}

	_, err = privdb.ExecContext(context.Background(),
		"BEGIN DBMS_CONNECTION_POOL.START_POOL(:1); END",
		poolName,
	)
	if err != nil {
		t.Logf("start pool failed: %v", err)
		return err
	}
	return nil
}

// _DRCP_CleanupPool remove a DRCP pool
// parameters
//   - poolName the name of the pool to be removed
func _DRCP_CleanupPool(t *testing.T, poolName string) error {
	t.Helper()

	drvConfig := NewOracleDriverConfig()

	drvConfig.Credentials.User = TestingConfig.Credentials.Username
	drvConfig.Credentials.Password = TestingConfig.Credentials.Password
	drvConfig.Credentials.LogonMode = TestingConfig.Credentials.LogonMode
	drvConfig.ConnectDescriptor = TestingConfig.GetConnectionDSN()

	privConnector, err := NewOracleConnector(drvConfig)
	if err != nil {
		t.Fatalf("create priv connector failed: %v", err)
	}

	privdb := sql.OpenDB(privConnector)
	defer func() {
		if err := privdb.Close(); err != nil {
			t.Errorf("close privdb: %v", err)
		}
	}()

	t.Logf("stopping pool %q", poolName)
	privdb.ExecContext(context.Background(),
		"BEGIN DBMS_CONNECTION_POOL.STOP_POOL(:1); END;",
		poolName,
	)

	t.Logf("removing pool %q", poolName)
	_, err = privdb.ExecContext(context.Background(),
		"BEGIN DBMS_CONNECTION_POOL.REMOVE_POOL(:1); END;",
		poolName,
	)
	if err != nil {
		t.Logf("remove pool failed: %v", err)
		return err
	}
	t.Logf("pool %q dropped", poolName)
	return nil
}

// TestDriver_DRCP_PoolName attempt to use DRCP with a specific pool name.
// Expectations: we should be attached to the specified pool
func TestDriver_DRCP_PoolName(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	dbInfo, _ := getRemoteServerDetails()
	if dbInfo.Version.Major < 23 {
		t.Skip("ADD_POOL API not available prior to 23ai")
	}

	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 19c EE Extreme")
	}

	testPoolName := "TestDriverDRCPPoolName"

	err := _DRCP_SetupPool(t, testPoolName)
	if err != nil {
		t.Fatalf("setup pool failed: %v", err)
	}

	defer _DRCP_CleanupPool(t, testPoolName)

	tests := []struct {
		name      string
		cfunc     func(poolName string, className string, purity string, config *TestConfig) (*sql.DB, error)
		className string
		poolName  string
	}{
		{
			name:      "using config",
			cfunc:     getDBUsingConfig,
			className: "TestDriverDRCPPoolName" + drvCommon.GenRandomString(2),
			poolName:  testPoolName,
		},
		{
			name:      "using EZconnect",
			cfunc:     getDBUsingEZConnect,
			className: "TestDriverDRCPPoolName" + drvCommon.GenRandomString(2),
			poolName:  testPoolName,
		},
		{
			name:      "using descriptor",
			cfunc:     getDBUsingDescriptor,
			className: "TestDriverDRCPPoolName" + drvCommon.GenRandomString(2),
			poolName:  testPoolName,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Logf("running %q.", tt.name)
			db, err := tt.cfunc(tt.poolName, tt.className, "", TestingConfig)
			if err != nil {
				t.Fatalf("open of DB failed [%v]", err)
			}
			defer func() {
				if err := db.Close(); err != nil {
					t.Errorf("close db: %v", err)
				}
			}()
			cnx, err := db.Conn(context.Background())
			if err != nil {
				t.Fatalf("get dedicated sql connection failed: %v", err)
			}
			defer cnx.Close()
			rows, err := cnx.QueryContext(context.Background(), "SELECT 1 FROM DUAL")
			if err != nil {
				t.Fatalf("select from DUAL failed: %v", err)
			}
			rows.Close()
			t.Logf("new connection created [%v]", cnx)

			// here we are already attached as going out of th pool attaches us.
			if !isDrcpAttached(t, tt.className, tt.poolName, "", dbInfo.Version.Major >= 23) {
				t.Errorf("Should be attached now")
			}

			t.Logf("TestDriver_DRCP_PoolName/%s Success", tt.poolName)
		})
	}
}

// TestDriver_DRCP_WrongPoolName attempt to use DRCP with a pool name that do not exists.
// Expectations: connection fail on
//
//	OGD-00091 - An error occurred during authentication: ORA-56500: DRCP: Pool not found
func TestDriver_DRCP_WrongPoolName(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	dbInfo, err := getRemoteServerDetails()
	if err != nil {
		t.Fatalf("get details of DB failed [%v]", err)
	}
	if dbInfo.Version.Major <= 19 {
		t.Skipf("Test not valid prior to 23")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}
	tConf := TestingConfig.Clone()
	tConf.Database.ServerType = common.ServerTypePooled

	config := NewOracleDriverConfig()

	config.Credentials.LogonMode = tConf.Credentials.LogonMode

	config.Credentials.User = tConf.Credentials.Username
	config.Credentials.Password = tConf.Credentials.Password

	config.ConnectionProperties.ServerType = common.ServerTypePooled
	config.ConnectionProperties.Drcp.ClassName = "TestDriverDRCPWrongPoolName" + drvCommon.GenRandomString(2)
	config.ConnectionProperties.Drcp.PoolName = "IDONOTEXIST"

	config.ConnectDescriptor = tConf.GetConnectionDSN()
	connector, err := NewOracleConnector(config)
	if err != nil {
		t.Fatalf("create connector failed: %v", err)
	}

	db := sql.OpenDB(connector)
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	}()

	_, err = db.Conn(context.Background())
	if err == nil {
		t.Fatalf("get sql connection expected to fail")
	}
	checkErrorRaised(t, err, oracleErrors.AuthenticatorError,
		"ORA-56500")
}

// TestDriver_DRCP_PoolName attempt to use DRCP with a specific pool name.
// Expectations: we should be attached to the specified pool
func TestDriver_DRCP_Purity(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	poolName := TestingConfig.Database.DrcpPoolName
	if len(poolName) == 0 {
		poolName = "SYS_DEFAULT_CONNECTION_POOL"
	}
	t.Logf("Testing Pool name: [%v]", poolName)

	dbInfo, _ := getRemoteServerDetails()

	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}

	tests := []struct {
		name      string
		cfunc     func(poolName string, className string, purity string, config *TestConfig) (*sql.DB, error)
		className string
		purity    string
	}{
		{
			name:      "using config",
			cfunc:     getDBUsingConfig,
			className: "TestDriverDRCPPurity" + drvCommon.GenRandomString(2),
			purity:    common.DrcpPurityNew,
		},
		{
			name:      "using EZconnect",
			cfunc:     getDBUsingEZConnect,
			className: "TestDriverDRCPPurity" + drvCommon.GenRandomString(2),
			purity:    common.DrcpPurityNew,
		},
		{
			name:      "using descriptor",
			cfunc:     getDBUsingDescriptor,
			className: "TestDriverDRCPPurity" + drvCommon.GenRandomString(2),
			purity:    common.DrcpPurityNew,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, err := tt.cfunc(poolName, tt.className, tt.purity, TestingConfig)
			defer func() {
				if err := db.Close(); err != nil {
					t.Errorf("close db: %v", err)
				}
			}()

			cnx, err := db.Conn(context.Background())
			if err != nil {
				t.Fatalf("get dedicated sql connection failed: %v", err)
			}

			t.Logf("new connection created [%v]", cnx)

			cnx.PingContext(context.Background())

			// here we are already attached as going out of th pool attaches us.
			if !isDrcpAttached(t, tt.className, "",
				tt.purity, dbInfo.Version.Major >= 23) {
				t.Errorf("Should be attached now")
			}
			cnx.Close()
			t.Logf("TestDriver_DRCP_Purity Success")
		})
	}

}

// TestDriver_DRCP_SessionChanged checks that when DRCP is enabled prepared statement
// can be used. I.e connection jumping between session do not affect the execution
func TestDriver_DRCP_SessionChanged(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	dbInfo, _ := getRemoteServerDetails()
	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}

	poolName := TestingConfig.Database.DrcpPoolName
	if len(poolName) == 0 {
		poolName = "SYS_DEFAULT_CONNECTION_POOL"
	}
	t.Logf("Testing Pool name: [%v]", poolName)

	db, err := getDBUsingConfig(poolName, "", "", TestingConfig)
	db.SetMaxOpenConns(10)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	defer db.Close()

	err = db.Ping()
	if err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	table := createObjectName("prepareStmt")

	t.Logf("New table for test %v", table)

	if err := createTable(context.Background(),
		db, table, map[string]string{"count": "INT"}); err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	defer func() {
		if e := dropTable(context.Background(), db, table); e != nil {
			t.Errorf("cleanup drop table %s failed: %v", table, e)
		}
	}()

	ins, err := db.Prepare("INSERT INTO " + table + " (count) VALUES (:count)")
	if err != nil {
		t.Fatalf("prepare on insert has failed: %v", err)
	}
	t.Logf("Insert prepare done")
	for n := 1; n <= 30; n++ {
		_, err := ins.Exec(n)
		if err != nil {
			t.Fatalf("insert(%d) = %v", n, err)
			t.Logf("Insert exec [%v] done", n)
		}

	}
	ins.Close()
	if err != nil {
		return
	}

	sel, err := db.Prepare("SELECT count FROM " + table + " ORDER BY count DESC")
	if err != nil {
		t.Fatalf("prepare on select has failed: %v", err)
	}
	defer sel.Close()
	t.Logf("select prepare done")
	for n := 1; n <= 30; n++ {
		rows, err := sel.Query()
		if err != nil || rows.Err() != nil {
			t.Fatalf("select(%d) = %v", n, err)
			t.Logf("select exec [%v] done", n)
		}
		rows.Close()
	}
}

// TestDriver_DRCP_SessionChangedBindSelect the same as TestDriver_DRCP_SessionChanged
// but for SELECT with binds
func TestDriver_DRCP_SessionChangedBindSelect(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	dbInfo, _ := getRemoteServerDetails()
	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}
	poolName := TestingConfig.Database.DrcpPoolName
	if len(poolName) == 0 {
		poolName = "SYS_DEFAULT_CONNECTION_POOL"
	}
	t.Logf("Testing Pool name: [%v]", poolName)

	db, err := getDBUsingConfig(poolName, "", "", TestingConfig)
	db.SetMaxOpenConns(10)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	defer db.Close()

	err = db.Ping()
	if err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	table := createObjectName("prepareStmt")

	t.Logf("New table for test %v", table)

	if err := createTable(context.Background(),
		db, table, map[string]string{"count": "INT"}); err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	defer func() {
		if e := dropTable(context.Background(), db, table); e != nil {
			t.Errorf("cleanup drop table %s failed: %v", table, e)
		}
	}()

	ins, err := db.Prepare("INSERT INTO " + table + " (count) VALUES (:count)")
	if err != nil {
		t.Fatalf("prepare on insert has failed: %v", err)
	}
	t.Logf("Insert prepare done")
	for n := 1; n <= 30; n++ {
		_, err := ins.Exec(n)
		if err != nil {
			t.Fatalf("insert(%d) = %v", n, err)
			t.Logf("Insert exec [%v] done", n)
		}

	}
	ins.Close()
	if err != nil {
		return
	}

	// now try with bound select
	bsel, err := db.Prepare("SELECT count FROM " + table + " WHERE count = :n")
	if err != nil {
		t.Fatalf("prepare SELECT: %v", err)
	}
	defer bsel.Close()

	for _, want := range []int64{1, 2} {
		var got int64
		if err := bsel.QueryRow(want).Scan(&got); err != nil {
			t.Fatalf("SELECT with n=%d: %v", want, err)
		}
		if got != want {
			t.Fatalf("SELECT with n=%d returned %d", want, got)
		}
	}
}

// TestDriver_DRCP_SessionChangedBindSelect the same as TestDriver_DRCP_SessionChanged
// but for PL/SQL statements
func TestDriver_DRCP_SessionChangedPLSQL(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}
	dbInfo, _ := getRemoteServerDetails()
	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}

	poolName := TestingConfig.Database.DrcpPoolName
	if len(poolName) == 0 {
		poolName = "SYS_DEFAULT_CONNECTION_POOL"
	}
	t.Logf("Testing Pool name: [%v]", poolName)

	db, err := getDBUsingConfig(poolName, "", "", TestingConfig)
	db.SetMaxOpenConns(10)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	defer db.Close()

	err = db.Ping()
	if err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	table := createObjectName("prepareStmt")

	t.Logf("New table for test %v", table)

	if err := createTable(context.Background(),
		db, table, map[string]string{"count": "INT"}); err != nil {
		t.Fatalf("failed to create table: %v", err)
	}

	defer func() {
		if e := dropTable(context.Background(), db, table); e != nil {
			t.Errorf("cleanup drop table %s failed: %v", table, e)
		}
	}()

	ins, err := db.Prepare("INSERT INTO " + table + " (count) VALUES (:count)")
	if err != nil {
		t.Fatalf("prepare on insert has failed: %v", err)
	}
	t.Logf("Insert prepare done")
	for n := 1; n <= 30; n++ {
		_, err := ins.Exec(n)
		if err != nil {
			t.Fatalf("insert(%d) = %v", n, err)
			t.Logf("Insert exec [%v] done", n)
		}

	}
	ins.Close()
	if err != nil {
		return
	}

	plsql, err := db.Prepare("BEGIN :result := :input + 1; END;")
	if err != nil {
		t.Fatalf("prepare PL/SQL: %v", err)
	}
	defer plsql.Close()

	for _, input := range []int64{10, 20} {
		var got int64
		if _, err := plsql.Exec(
			sql.Named("result", sql.Out{Dest: &got}),
			sql.Named("input", input),
		); err != nil {
			t.Fatalf("PL/SQL with input=%d: %v", input, err)
		}
		if want := input + 1; got != want {
			t.Fatalf("PL/SQL with input=%d returned %d, want %d", input, got, want)
		}
	}
}

// TestDriver_DRCP_SessionCheck verifies DRCP attachment by checking session IDs.
//  1. grab a connection and get remote session ID
//  2. close it
//  3. grab a second connection and get remote session ID
//  4. grab a third connection and get remote session ID
//  5. expect the second cnx to have session of the first one
//  6. expect the third one to get a new session
func TestDriver_DRCP_SessionCheck(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	dbInfo, _ := getRemoteServerDetails()
	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}

	poolName := TestingConfig.Database.DrcpPoolName
	if len(poolName) == 0 {
		poolName = "SYS_DEFAULT_CONNECTION_POOL"
	}
	t.Logf("Testing Pool name: [%v]", poolName)

	db, err := getDBUsingConfig(poolName, "", "", TestingConfig)
	db.SetMaxOpenConns(2)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}

	cnx, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("failed to grab a connection: %v", err)
	}

	info, err := getConnectionDetails(cnx)
	if err != nil {
		cnx.Close()
		t.Fatalf("failed to fetch connection info: %v", err)
	}
	t.Logf("Connection session: %s", info.String())
	queryContext, err := cnx.QueryContext(context.Background(), "SELECT 1 FROM DUAL")
	if err != nil {
		t.Fatalf("failed to perform simple request: %v", err)
	}
	queryContext.Close()
	cnx.Close()

	cnx1, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("failed to grab a connection: %v", err)
	}
	info1, err := getConnectionDetails(cnx1)
	if err != nil {
		t.Fatalf("failed to fetch connection info: %v", err)
	}

	cnx2, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("failed to grab a connection: %v", err)
	}
	queryContext, err = cnx2.QueryContext(context.Background(), "SELECT 1 FROM DUAL")
	info2, err := getConnectionDetails(cnx2)
	if err != nil {
		t.Fatalf("failed to fetch connection info: %v", err)
	}
	queryContext.Close()

	t.Logf("Connection 1 session: %s", info1.String())
	t.Logf("Connection 2 session: %s", info2.String())

	// at this stage we expect cnx1 to be attached to session opened the first time
	// and that cnx2 to a new one
	if info2.Id == info.Id {
		t.Errorf("id should not match: info2 %s == info %s", info2.Id, info.Id)
	}

	cnx1.Close()
	cnx2.Close()

}

// TestDriver_DRCP_SessionConcurrentCheck verifies DRCP attachment by checking session IDs.
// same as TestDriver_DRCP_SessionCheck but using routines and DB pool
func TestDriver_DRCP_SessionConcurrentCheck(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}
	dbInfo, _ := getRemoteServerDetails()
	if strings.HasPrefix(dbInfo.ProductName, "Oracle AI Database 26ai") {
		// waiting for pipeline to be fixed for 26ai
		t.Skip("test are failing on 26")
	}
	if strings.HasPrefix(dbInfo.ProductName, "Oracle Database 19c EE Extreme Perf") {
		// waiting for pipeline to be fixed for 19c EE Extreme
		t.Skip("test are failing on 19c EE Extreme")
	}

	poolName := TestingConfig.Database.DrcpPoolName
	if len(poolName) == 0 {
		poolName = "SYS_DEFAULT_CONNECTION_POOL"
	}
	t.Logf("Testing Pool name: [%v]", poolName)

	db, err := getDBUsingConfig(poolName, "", "", TestingConfig)
	db.SetMaxOpenConns(2)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}

	var sessionId string
	var sessionId2 string
	db.QueryRow("SELECT SYS_CONTEXT('USERENV', 'SID') AS sid FROM DUAL").Scan(&sessionId)
	t.Logf("Session id: %s", sessionId)

	type result struct {
		err error
		id  string
	}
	var sem = make(chan *result)

	go func() {
		sem <- &result{}
		var ID string

		_, err := db.ExecContext(
			context.Background(),
			`
    BEGIN
        DBMS_SESSION.SLEEP(4);
        SELECT SYS_CONTEXT('USERENV', 'SID')
        INTO :1
        FROM DUAL;
    END;`,
			sql.Out{Dest: &ID},
		)
		if err != nil {
			sem <- &result{err: err, id: "ID"}
		}

		sem <- &result{err: nil, id: ID}
	}()

	<-sem

	db.QueryRow("SELECT SYS_CONTEXT('USERENV', 'SID') AS sid FROM DUAL").Scan(&sessionId2)
	t.Logf("Session id: %s", sessionId2)

	res := <-sem
	if res.err != nil {
		t.Fatalf("failed in routine %v", res.err)
	}
	t.Logf("Sleeping connection session ID: %s", res.id)

	if res.id == sessionId2 {
		t.Fatalf("session ID should not match: session ID %s", sessionId2)
	}

	if res.id != sessionId {
		t.Fatalf("session ID should  match: session ID %s", sessionId)
	}

}
