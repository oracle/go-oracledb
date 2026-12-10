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

package config

import (
	"container/list"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
	"golang.org/x/text/language"
)

// configuration root node name
const configurationRootName = "oracle.go"

// OracleDriverProperties defines driver-level configuration options that affect
// how Oracle driver behavior upon request exchanges with the remote database.
type OracleDriverProperties struct {
	// When enabled, SQL NULL values are returned as nil. When disabled, legacy
	// or type-specific zero-value handling may be used depending on the decoder.
	StrictNullValueHandling bool `default:"true" help:"if true, NULLs column values are returned as nil"`
	// DefaultLobPrefetchSize sets the default amount of LOB data, in bytes, to
	// prefetch when reading LOB columns.
	//
	// The default is 32 MiB.
	DefaultLobPrefetchSize int `default:"33554432" validator:"validateZeroOrPositive"  help:"default prefetch size"`
	// StatementCancellationTimeout sets the timeout, in seconds, for cancelling
	// a statement after its context is cancelled.
	StatementCancellationTimeout int `propertyName:"statementCancellationTimeout" default:"10" validator:"validateZeroOrPositive" help:"sets the timeout duration in seconds for statement cancellation"`
}

func (config OracleDriverProperties) String() string {
	return toString(&config)
}

func (config OracleDriverProperties) IsStrictNullValueHandling() bool {
	return config.StrictNullValueHandling
}

func (config OracleDriverProperties) GetDefaultLobPrefetchSize() int {
	return config.DefaultLobPrefetchSize
}

func (config OracleDriverProperties) GetStatementCancellationTimeout() int {
	return config.StatementCancellationTimeout
}

// OracleConnectionProperties contains DSN-capable connection properties used
// for transport, failover, load balancing, TLS, wallet, service identification,
// proxy, and timeout behavior.
type OracleConnectionProperties struct {
	// SSLServerCertDN specifies the distinguished name (DN) expected in the
	// database server certificate.
	SSLServerCertDN string `ns_name:"ssl_server_cert_dn" default:"" help:"specifies the distinguished name (DN) of the database server"`

	// SSLServerDNMatch enables matching the database server certificate DN
	// against SSLServerCertDN during TLS negotiation.
	SSLServerDNMatch bool `ns_name:"ssl_server_dn_match" default:"true" validator:"validateBoolean" help:"specifies the distinguished name (DN) of the database server"`

	// SSLAllowWeakDNMatch allows less strict distinguished-name matching during
	// TLS certificate validation.
	SSLAllowWeakDNMatch bool `ns_name:"ssl_allow_weak_dn_match" validator:"validateBoolean" default:"false"`

	// WalletLocation sets the directory containing Oracle wallets. Its
	// my_wallet_directory alias is accepted in connection parameters.
	WalletLocation string `ns_name:"wallet_location" aliases:"my_wallet_directory" default:"" help:"sets the directory containing the Oracle wallets"`

	// HttpsProxy sets an unauthenticated HTTP CONNECT proxy hostname or IP
	// address used to tunnel TCPS client connections. Proxy authentication and
	// the Proxy-Authorization header are not supported.
	HttpsProxy string `ns_name:"https_proxy" default:"" help:"sets an unauthenticated HTTP CONNECT proxy hostname or IP address for tunneling TCPS client connections"`

	// HttpsProxyPort sets the HTTP CONNECT proxy port used to tunnel TCPS
	// client connections.
	HttpsProxyPort int `ns_name:"https_proxy_port" default:"80" help:"sets an HTTP CONNECT proxy port for tunneling TCPS client connections"`

	// ConnectTimeout sets the timeout, in seconds, for establishing an Oracle
	// Net connection.
	ConnectTimeout int `ns_name:"connect_timeout" default:"0" validator:"validateDurationSeconds" help:"sets the timeout duration in seconds for an application to establish an Oracle Net connection"`

	// ExpireTime sets the interval, in minutes, for sending probes that verify
	// whether connections are still active.
	ExpireTime int `ns_name:"expire_time" default:"0" validator:"validateZeroOrPositive" help:"sets a time interval in minutes to send probes to verify that connections are active"`

	// Failover enables or disables connect-time failover when multiple hosts are
	// configured.
	Failover bool `ns_name:"failover" default:"true" validator:"validateBoolean" help:"enables or disables connect-time failover for multiple hosts"`

	// LoadBalance enables or disables Oracle client load balancing when multiple
	// hosts are configured.
	LoadBalance bool `ns_name:"load_balance" default:"false" validator:"validateBoolean" help:"enables or disables Oracle client load balancing for multiple hosts"`

	// ReceiveBufSize sets the TCP or TCPS socket receive buffer size, in bytes.
	ReceiveBufSize int `ns_name:"recv_buf_size" validator:"validateZeroOrPositive" help:"sets the TCP/TCPS socket receive buffer size in bytes"`

	// SendBufSize sets the TCP or TCPS socket send buffer size, in bytes.
	SendBufSize int `ns_name:"send_buf_size" validator:"validateZeroOrPositive" help:"sets the TCP/TCPS socket send buffer size in bytes"`

	// Sdu sets the Oracle Net Session Data Unit packet size, in bytes.
	Sdu int `ns_name:"sdu" validator:"validateZeroOrPositive" help:"sets the Oracle Net Session Data Unit (SDU) packet size in bytes"`

	// Compression requests Oracle Net network compression. Enabled compression
	// defaults to the supported high-level zlib algorithm.
	Compression bool `ns_name:"compression" default:"false" validator:"validateBoolean" help:"enables Oracle Net network compression"`

	// SourceRoute enables routing through multiple hosts.
	SourceRoute bool `ns_name:"source_route" default:"false" validator:"validateBoolean" help:"enables network routing through multiple hosts"`

	// ReceiveTimeout sets the Oracle Net receive timeout. It accepts Oracle Net
	// or Go duration syntax, such as "5sec" or "500ms".
	ReceiveTimeout string `ns_name:"recv_timeout" validator:"validateDurationString" help:"sets the Oracle Net receive timeout"`

	// SendTimeout sets the Oracle Net send timeout. It accepts Oracle Net or Go
	// duration syntax, such as "5sec" or "500ms".
	SendTimeout string `ns_name:"send_timeout" validator:"validateDurationString" help:"sets the Oracle Net send timeout"`

	// Enable contains the Oracle Net ENABLE value, such as BROKEN.
	Enable string `ns_name:"enable" help:"sets the Oracle Net ENABLE value"`

	// CompressionLevels contains comma-separated Oracle Net compression levels.
	// Accepted values are low and high.
	CompressionLevels string `ns_name:"compression_levels" validator:"validateCompressionLevels" help:"sets Oracle Net compression levels (low or high)"`

	// TypeOfService contains the Oracle Net type-of-service value.
	TypeOfService string `ns_name:"type_of_service" help:"sets the Oracle Net type of service"`

	// ConnectionIDPrefix prefixes generated Oracle Net connection identifiers.
	ConnectionIDPrefix string `ns_name:"connection_id_prefix" tns_section:"CONNECT_DATA" help:"prefixes generated Oracle Net connection identifiers"`

	// ServiceName identifies the database service requested by the client.
	ServiceName string `ns_name:"service_name" tns_section:"CONNECT_DATA" help:"identifies the database service"`

	// SID identifies a database instance by its Oracle system identifier.
	SID string `ns_name:"sid" tns_section:"CONNECT_DATA" help:"identifies a database instance by SID"`

	// ServiceTag contains the Oracle Net service tag.
	ServiceTag string `ns_name:"service_tag" tns_section:"CONNECT_DATA" help:"sets the Oracle Net service tag"`

	// InstanceName identifies a particular database instance.
	InstanceName string `ns_name:"instance_name" tns_section:"CONNECT_DATA" help:"identifies a database instance"`

	// FailoverMode contains a scalar Oracle Net client failover mode.
	FailoverMode string `ns_name:"failover_mode" tns_section:"CONNECT_DATA" help:"sets the Oracle Net client failover mode"`

	// HS enables heterogeneous services when set in CONNECT_DATA.
	HS string `ns_name:"hs" tns_section:"CONNECT_DATA" help:"enables heterogeneous services"`

	// RDBDatabase identifies a remote database when applicable.
	RDBDatabase string `ns_name:"rdb_database" tns_section:"CONNECT_DATA" help:"identifies a remote database"`

	// GlobalName identifies the requested global database name.
	GlobalName string `ns_name:"global_name" tns_section:"CONNECT_DATA" help:"sets the requested global database name"`

	// RetryCount sets how many additional times the configured host list is
	// traversed when attempting to connect. Negative values are normalized to 0.
	RetryCount int `ns_name:"retry_count" default:"0" validator:"validateRetryCount" help:"sets the number of times the list of hosts is traversed when attempting to connect to Oracle Database"`

	// RetryDelay sets the delay, in seconds, between retries of host-list
	// traversal.
	RetryDelay int `ns_name:"retry_delay" default:"0" validator:"validateDurationSeconds" help:"sets the delay in seconds between retries of host list traversal"`

	// TransportConnectTimeout sets the transport-level timeout, in seconds, for
	// establishing a connection to an Oracle database.
	TransportConnectTimeout int `ns_name:"transport_connect_timeout" default:"0" validator:"validateDurationSeconds" help:"sets the transport connect timeout duration in seconds for a client to establish an Oracle Net connection to an Oracle database"`

	// UseSNI enables Server Name Indication (SNI) for TLS connections.
	UseSNI bool `ns_name:"use_sni" default:"false" validator:"validateBoolean" help:"enables Server Name Indication (SNI) for TLS connections"`

	// ServerType selects the Oracle server mode. It is encoded as SERVER in
	// CONNECT_DATA and may be supplied by the config, DSN query, or descriptor.
	ServerType string `ns_name:"server" tns_section:"CONNECT_DATA" default:"" validator:"validateServerType" help:"sets the remote server type (POOLED|DEDICATED|SHARED)"`
}

// String implements the Stringer interface
func (config OracleConnectionProperties) String() string {
	return toString(&config)
}

// ToNSConnectionParameters look for parameters that have the ns_name tag assigned
// to build a query parameter string compatible with the NS layer.
func (config *OracleDriverConfig) ToNSConnectionParameters() string {
	var sb strings.Builder
	var subsb strings.Builder
	var parameterValue string = ""
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		subsb.Reset()
		NsNAme := field.element.Tag.Get("ns_name")
		if len(NsNAme) != 0 {
			// we discard conversion error as we trust default value
			switch field.elementValue.Kind() {
			case reflect.String:
				v := field.elementValue.String()
				if len(v) == 0 {
					continue
				}
				// skip empty strings
				if strings.Count(v, " ") != 0 || strings.Count(v, "=") != 0 {
					// quote it if not already quoted
					isQuoted := len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"'
					if isQuoted {
						parameterValue = v
					} else {
						parameterValue = fmt.Sprintf("\"%s\"", v)
					}
				} else {
					parameterValue = v
				}

			case reflect.Bool:
				parameterValue = strconv.FormatBool(field.elementValue.Bool())
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				parameterValue = strconv.FormatInt(field.elementValue.Int(), 10)
			}
			if len(parameterValue) > 0 {
				if sb.Len() > 0 {
					sb.WriteString("&")
				}
				sb.WriteString(fmt.Sprintf("%s=%s", NsNAme, parameterValue))
			}

		}
	}
	return sb.String()
}

// OracleLoggingConfig defines logging options for the Oracle driver.
//
// It controls the driver log level, log destination, whether sensitive values
// may be written to logs, and whether an existing log file is truncated at
// startup. Internal fields are used by the configuration parser and are not
// intended to be set by users.
type OracleLoggingConfig struct {
	_allConfigurationField *list.List `internal:"true"`
	_configKeysPrefix      string     `internal:"true"`
	// Level sets the driver logging level.
	Level string `default:"ERROR" validator:"validateLoggingLevel" help:"driver logging level"`

	// Destination sets where driver logs are written.
	//
	// Valid values include a file path, STDOUT, STDERR, or NULL.
	Destination string `default:"NULL" help:"driver logging destination, can be a file path, STDOUT, STDERR or NULL"`

	// IncludeSensitive enables logging of sensitive information.
	//
	// This should be used carefully because logs may contain credentials,
	// connection details, SQL bind values, or application data.
	IncludeSensitive bool `default:"false" help:"activate sensitive logging information"`

	// Truncate controls whether the log file is truncated at startup.
	Truncate bool `default:"false" help:"truncate log file at startup"`
}

// NewOracleLoggingConfig creates a new driver configuration
// All fields' default value are applied
// This method is the only supported way to create a new OracleLoggingConfig
func NewOracleLoggingConfig() *OracleLoggingConfig {
	newConfig := OracleLoggingConfig{}
	newConfig._configKeysPrefix = configurationRootName + ".logging"
	newConfig._allConfigurationField = list.New()
	e := reflect.ValueOf(&newConfig).Elem()
	for i := 0; i < e.NumField(); i++ {
		newConfig._allConfigurationField.PushBack(&_fieldListElem{
			name:         fmt.Sprintf("%s.%s", newConfig._configKeysPrefix, e.Type().Field(i).Name),
			element:      e.Type().Field(i),
			elementValue: e.Field(i)})
	}
	var toBedropped *list.Element
	for item := newConfig._allConfigurationField.Front(); item != nil; item = item.Next() {
		if toBedropped != nil {
			// previous encountered struct need to be dropped
			newConfig._allConfigurationField.Remove(toBedropped)
			toBedropped = nil
		}
		field := item.Value.(*_fieldListElem)
		if shouldExpandConfigurationField(field) {
			for i := 0; i < field.element.Type.NumField(); i++ {
				fullQualifiedName := fmt.Sprintf("%s.%s", field.name, field.element.Type.Field(i).Name)
				newConfig._allConfigurationField.PushBack(&_fieldListElem{
					name:         fullQualifiedName,
					element:      field.element.Type.Field(i),
					elementValue: field.elementValue.Field(i)})
			}
			toBedropped = item
		}
	}

	// apply default values
	for item := newConfig._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		defaultValue := field.element.Tag.Get("default")
		if len(defaultValue) != 0 {
			// we discard conversion error as we trust default value
			switch field.elementValue.Kind() {
			case reflect.String:
				field.elementValue.Set(reflect.ValueOf(defaultValue))
			case reflect.Bool:
				v, _ := strconv.ParseBool(defaultValue)
				field.elementValue.SetBool(v)
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				v, _ := strconv.Atoi(defaultValue)
				field.elementValue.SetInt(int64(v))
			}
		}

	}
	return &newConfig
}

// populateFlags create all logging configuration flags.
func (config *OracleLoggingConfig) populateFlags() {
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		if visible, ok := field.element.Tag.Lookup("cliVisible"); ok {
			if strings.Compare(visible, "false") == 0 {
				continue
			}
		}
		if visible, ok := field.element.Tag.Lookup("internal"); ok {
			if strings.Compare(visible, "true") == 0 {
				continue
			}
		}
		ciName := field.name
		ciDescription := field.element.Tag.Get("help")
		switch field.element.Type.Kind() {
		case reflect.String:
			flag.String(ciName, "", ciDescription)
		case reflect.Bool:
			flag.Bool(ciName, false, ciDescription)
		case reflect.Int, reflect.Int8, reflect.Int32:
			flag.Int(ciName, -1, ciDescription)
		case reflect.Uint64, reflect.Int64:
			flag.Int64(ciName, -1, ciDescription)
		}
		_allFlags[ciName] = true
	}
}
func (config OracleLoggingConfig) String() string {
	return toString(&config)
}

func (config *OracleLoggingConfig) GetDestination() string {
	return config.Destination
}

func (config *OracleLoggingConfig) GetLevel() string {
	return config.Level
}

func (config *OracleLoggingConfig) GetIncludeSensitive() bool {
	return config.IncludeSensitive
}

func (config *OracleLoggingConfig) GetTruncate() bool {
	return config.Truncate
}

// AssignFromEnv updates the logging configuration from environment variables.
//
// For each configured field, AssignFromEnv looks up the corresponding
// environment variable name, validates the value when the field declares a
// validator tag, converts the string value to the field type, and assigns it to
// the config.
//
// Fields without a matching environment variable are left unchanged.
//
// AssignFromEnv returns the first validation, conversion, or assignment error it
// encounters.
func (config *OracleLoggingConfig) AssignFromEnv() error {
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		// populate from env
		if ev, ok := os.LookupEnv(_getEnvironmentVarName(field.name)); ok {
			validatorName := field.element.Tag.Get("validator")
			if len(validatorName) > 0 {
				validatedValue, err := _fieldsValidators[validatorName](reflect.ValueOf(ev), field.name)
				if err == nil {
					if err := setFieldValue(field, validatedValue); err != nil {
						return err
					}
				} else {
					return err
				}
			} else {
				switch field.elementValue.Kind() {
				case reflect.String:
					if err := setFieldValue(field, ev); err != nil {
						return err
					}
				case reflect.Bool:
					v, err := strconv.ParseBool(ev)
					if err != nil {
						return err
					} else {
						if err := setFieldValue(field, v); err != nil {
							return err
						}
					}
				case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
					v, err := strconv.Atoi(ev)
					if err != nil {
						return err
					}
					if err := setFieldValue(field, v); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// AssignFromFlags updates the logging configuration from command-line flags.
//
// AssignFromFlags considers only flags that were explicitly set by the user. For
// each matching configuration field, it validates the flag value when the field
// declares a validator tag, converts the value to the field type, and assigns it
// to the config.
//
// Configuration fields without a matching explicit flag are left unchanged.
//
// AssignFromFlags returns the first validation, conversion, or assignment error
// it encounters.
func (config *OracleLoggingConfig) AssignFromFlags() error {

	if !flag.Parsed() {
		flag.Parse()
	}

	// grab used flags
	enabledFlagsMap := make(map[string]flag.Value)

	flag.Visit(func(f *flag.Flag) {
		enabledFlagsMap[(*f).Name] = f.Value
	})

	var maxIter = len(enabledFlagsMap)
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		if maxIter == 0 {
			// no need to loop further
			break
		}
		field := item.Value.(*_fieldListElem)
		fValue, ok := enabledFlagsMap[field.name]
		if ok {
			maxIter--
			validatorName := field.element.Tag.Get("validator")
			if len(validatorName) > 0 {
				validatedValue, err := _fieldsValidators[validatorName](reflect.ValueOf(fValue.String()), field.name)
				if err == nil {
					if err := setFieldValue(field, validatedValue); err != nil {
						return err
					}
				} else {
					return err
				}
			} else {
				switch field.elementValue.Kind() {
				case reflect.String:
					ps := fValue.(flag.Getter).Get().(string)
					if err := setFieldValue(field, ps); err != nil {
						return err
					}
				case reflect.Bool:
					ps := fValue.(flag.Getter).Get().(bool)
					if err := setFieldValue(field, ps); err != nil {
						return err
					}
				case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
					ps := fValue.(flag.Getter).Get().(int)
					if err := setFieldValue(field, ps); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// OracleNLSParameters contains locale and NLS settings used by the driver and
// database session.
type OracleNLSParameters struct {
	// ClientLanguage selects the language used for driver error messages.
	// English, French, and Spanish are supported; other languages fall back to English.
	ClientLanguage language.Tag `default:"en" cliVisible:"true" validator:"validateLanguage" help:"driver language to be used"`
	// Language sets the default database language for the session.
	Language string `default:"AMERICAN" help:"specifies the default language of the database"`
	// Territory sets the database territory whose formatting conventions are used.
	Territory string `default:"AMERICA" help:"the name of the territory whose conventions are to be followed for day and week numbering"`
}

func (config OracleNLSParameters) String() string {
	return toString(&config)
}

// OracleCredentials contains the database authentication settings used when
// establishing a new Oracle connection.
type OracleCredentials struct {
	// User is the database user name used for authentication.
	User string ` validator:"validateUserName" help:"the database user"`
	// LogonMode sets the administrative logon mode, such as SYSDBA or SYSOPER.
	LogonMode string `propertyName:"logon_mode" default:"" validator:"validateLogonMode" help:"specifies the logon mode for the connection"`
	// Password stores the database password configuration.
	Password string `cliVisible:"false" sensitive:"true"`

	// TokenAuth specifies the token authentication mechanism requested by the
	// connection configuration or DSN.
	TokenAuth string `ns_name:"token_auth" default:"" validator:"validateTokenAuth" help:"specifies the token authentication mechanism"`

	// TokenLocation specifies the file or directory containing token material
	// used by token authentication.
	TokenLocation string `ns_name:"token_location" default:"" validator:"validateTokenLocation" help:"specifies the location of token material"`
}

func (config OracleCredentials) String() string {
	return toString(&config)
}

func toString(item interface{}) string {
	var sb strings.Builder
	sb.WriteString("{")
	e := reflect.ValueOf(item).Elem()
	for i := 0; i < e.NumField(); i++ {
		if strings.Compare(e.Type().Field(i).Tag.Get("internal"), "true") == 0 {
			// internal field, not to be taken into account
			continue
		}
		sb.WriteString(e.Type().Field(i).Name)
		sb.WriteString("=")
		if strings.Compare(e.Type().Field(i).Tag.Get("sensitive"), "true") == 0 {
			sb.WriteString("*****")
		} else {
			switch e.Type().Field(i).Type.Kind() {
			case reflect.Struct:
				// rely on implementing the Stringer interface
				sb.WriteString(fmt.Sprintf("%v", e.Field(i).Interface()))
			case reflect.String:
				sb.WriteString(e.Field(i).String())
			case reflect.Bool:
				sb.WriteString(strconv.FormatBool(e.Field(i).Bool()))
			case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
				sb.WriteString(strconv.FormatInt(e.Field(i).Int(), 10))
			}
		}
		sb.WriteString(",")
	}
	sb.WriteString("}")
	return sb.String()
}

// OracleDriverConfig Driver configuration template type.
//
// Field tags used:
//   - internal: the field is not considered as configuration item
//   - cliVisible: the field is not expose as cli flag
//   - propertyName: field property alias name to use instead of field's name
//   - ns_name: field property EZ connect format equivalent
//   - default: field default value as string
//   - help: field usage set in flags.
//   - validator: field validator func to be call before setting a value
//   - isConfigGroup: When set, this indicates that the field is a nested configuration group
//     that must be processed. Some fields are structs, like language.Tag but should not be
//     treated as group of configuration but as configuration value (see shouldExpandConfigurationField() )
type OracleDriverConfig struct {
	_allConfigurationField *list.List `internal:"true"`
	_configKeysPrefix      string     `internal:"true"`
	// ConnectDescriptor is the EZConnect string or TNS descriptor for the database.
	ConnectDescriptor string `help:"The connection descriptor for the remote database."`
	// Credentials contains the user name, password, and authentication mode.
	Credentials OracleCredentials `isConfigGroup:"true"`
	// DriverProperties configures driver behavior that is independent of a network endpoint.
	DriverProperties OracleDriverProperties `isConfigGroup:"true"`
	// ConnectionProperties contains default Oracle Net settings for connection attempts.
	ConnectionProperties OracleConnectionProperties `isConfigGroup:"true"`
	// Locale contains the language and territory settings used by the driver.
	Locale OracleNLSParameters `isConfigGroup:"true"`
}

// populateFlags create all configuration flags.
// Each (sub)field in OracleDriverConfig are define as flags.
// Fields that have the tag cliVisible set to false are not exposed
// This method is for internal use only and is supposed to be called only once.
func (config *OracleDriverConfig) populateFlags() {
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		if visible, ok := field.element.Tag.Lookup("cliVisible"); ok {
			if strings.Compare(visible, "false") == 0 {
				continue
			}
		}
		ciName := field.name
		ciDescription := field.element.Tag.Get("help")
		switch field.element.Type.Kind() {
		case reflect.String:
			flag.String(ciName, "", ciDescription)
		case reflect.Bool:
			flag.Bool(ciName, false, ciDescription)
		case reflect.Int, reflect.Int8, reflect.Int32:
			flag.Int(ciName, -1, ciDescription)
		case reflect.Uint64, reflect.Int64:
			flag.Int64(ciName, -1, ciDescription)
		case reflect.Float32, reflect.Float64:
			flag.Float64(ciName, -1, ciDescription)
		case reflect.Struct:
			if len(field.element.Tag.Get("validator")) > 0 {
				flag.String(ciName, "", ciDescription)
			}
		}
		_allFlags[ciName] = true
	}
}

// Clone clones this configuration.
func (config *OracleDriverConfig) Clone() *OracleDriverConfig {
	clone := NewOracleDriverConfig()
	clonedItem := clone._allConfigurationField.Front()
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		clonedField := clonedItem.Value.(*_fieldListElem)
		clonedField.elementValue.Set(field.elementValue)
		clonedItem = clonedItem.Next()
	}
	return clone
}

// NewOracleDriverConfig creates a new driver configuration
// All fields' default value are applied
// This method is the only supported way to create a new OracleDriverConfig
func NewOracleDriverConfig() *OracleDriverConfig {
	newConfig := OracleDriverConfig{}
	newConfig._configKeysPrefix = configurationRootName
	newConfig._allConfigurationField = list.New()
	e := reflect.ValueOf(&newConfig).Elem()
	for i := 0; i < e.NumField(); i++ {
		if strings.Compare(e.Type().Field(i).Tag.Get("internal"), "true") == 0 {
			// internal field, not to be taken into account
			continue
		}
		publicName := e.Type().Field(i).Tag.Get("propertyName")
		if len(publicName) == 0 {
			publicName = e.Type().Field(i).Name
		}
		newConfig._allConfigurationField.PushBack(&_fieldListElem{
			name:         fmt.Sprintf("%s.%s", newConfig._configKeysPrefix, publicName),
			element:      e.Type().Field(i),
			elementValue: e.Field(i),
			nsNameUpper:  strings.ToUpper(e.Type().Field(i).Tag.Get("ns_name"))})
	}
	var toBedropped *list.Element
	for item := newConfig._allConfigurationField.Front(); item != nil; item = item.Next() {
		if toBedropped != nil {
			// previous encountered struct need to be dropped
			newConfig._allConfigurationField.Remove(toBedropped)
			toBedropped = nil
		}
		field := item.Value.(*_fieldListElem)
		if shouldExpandConfigurationField(field) {
			for i := 0; i < field.element.Type.NumField(); i++ {
				publicName := field.element.Type.Field(i).Tag.Get("propertyName")
				if len(publicName) == 0 {
					publicName = field.element.Type.Field(i).Name
				}
				fullQualifiedName := fmt.Sprintf("%s.%s", field.name, publicName)
				newConfig._allConfigurationField.PushBack(&_fieldListElem{
					name:         fullQualifiedName,
					element:      field.element.Type.Field(i),
					elementValue: field.elementValue.Field(i),
					nsNameUpper:  strings.ToUpper(field.element.Type.Field(i).Tag.Get("ns_name"))})
			}
			toBedropped = item
		}
	}

	// apply default values
	for item := newConfig._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		defaultValue := field.element.Tag.Get("default")
		if len(defaultValue) != 0 {
			if err := setFieldValueFromString(field, defaultValue); err != nil {
				common.Odl.Debug("Invalid default value", "field", field.name, "err", err)
			}
		}
	}
	return &newConfig
}

// validator signature
// parameters:
//
//	value: the value to be validated
//	valueName: value (configuration item) name. used in message in case of error
//
// returns:
//
//	the validated value
//	error if any
type validatorFunc func(value reflect.Value, valueName string) (any, error)

// validators functions map
var _fieldsValidators map[string]validatorFunc

// keep track of all defined flags
var _allFlags map[string]bool

// loadFromFlags assigns configuration item value from values found in application flags
// For each configuration field, the corresponding flag is checked for assigned value.
// If a flag value is set, it is applied to the field.
// error: if flag value did not pass  validator (if any) checks.
func (config *OracleDriverConfig) loadFromFlags() error {
	// grab used flags
	enabledFlagsMap := make(map[string]flag.Value)
	flag.Visit(func(f *flag.Flag) {
		enabledFlagsMap[(*f).Name] = f.Value
	})
	var maxIter = len(enabledFlagsMap)
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		if maxIter == 0 {
			// no need to loop further
			break
		}
		field := item.Value.(*_fieldListElem)
		fValue, ok := enabledFlagsMap[field.name]
		if ok {
			maxIter--
			validatorName := field.element.Tag.Get("validator")
			if len(validatorName) > 0 {
				validatedValue, err := _fieldsValidators[validatorName](reflect.ValueOf(fValue.String()), field.name)
				if err == nil {
					if err := setFieldValue(field, validatedValue); err != nil {
						return err
					}
				} else {
					return err
				}
			} else {
				switch field.elementValue.Kind() {
				case reflect.String:
					ps := fValue.(flag.Getter).Get().(string)
					if err := setFieldValue(field, ps); err != nil {
						return err
					}
				case reflect.Bool:
					ps := fValue.(flag.Getter).Get().(bool)
					if err := setFieldValue(field, ps); err != nil {
						return err
					}
				case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
					ps := fValue.(flag.Getter).Get().(int)
					if err := setFieldValue(field, ps); err != nil {
						return err
					}
				default:
					common.Odl.Debug("Type not supported")
				}
			}
		}
	}
	return nil
}

// doFieldNameMatches reports whether name matches a field's full configuration
// name, property name, Oracle Net name or alias, or JSON name.
func doFieldNameMatches(name string, field *_fieldListElem) bool {
	if strings.EqualFold(name, field.name) {
		return true
	}
	if strings.EqualFold(name, field.element.Tag.Get("propertyName")) {
		return true
	}
	if doFieldNSNameMatches(name, field) {
		return true
	}
	jsonTag := field.element.Tag.Get("json")
	sjsonTag := strings.SplitN(jsonTag, ",", 2)
	if strings.EqualFold(name, sjsonTag[0]) {
		return true
	}
	return false
}

// findConfigurationField returns metadata for the configuration field that
// matches a configuration, Oracle Net, alias, or JSON name. It also lets DSN
// handling identify the declared CONNECT_DATA field without a separate name map.
//
// Input:
//   - key: configuration or DSN field name to match.
//
// Output:
//   - *_fieldListElem: matching field metadata, or nil when key is unknown.
func (config *OracleDriverConfig) findConfigurationField(key string) *_fieldListElem {
	for element := config._allConfigurationField.Front(); element != nil; element = element.Next() {
		field := element.Value.(*_fieldListElem)
		if doFieldNameMatches(key, field) {
			return field
		}
	}
	return nil
}

// doFieldNSNameMatches reports whether name matches a field's Oracle Net name
// or one of its declared aliases.
//
// Input:
//   - name: descriptor or query parameter name to match.
//   - field: configuration field metadata containing the Oracle Net name and aliases.
//
// Output:
//   - bool: true when name matches the field name or one of its aliases,
//     ignoring case.
func doFieldNSNameMatches(name string, field *_fieldListElem) bool {
	if strings.EqualFold(name, field.element.Tag.Get("ns_name")) {
		return true
	}
	for _, alias := range strings.Split(field.element.Tag.Get("aliases"), ",") {
		if alias = strings.TrimSpace(alias); alias != "" && strings.EqualFold(name, alias) {
			return true
		}
	}
	return false
}

// loadFromMap assigns values whose keys match declared configuration fields.
// Unknown keys are ignored.
//
// Input:
//   - configItems: configuration names and string values to assign.
//
// Output:
//   - error: validation or conversion failure for a matched field value.
func (config *OracleDriverConfig) loadFromMap(configItems map[string]string) error {
	for configItemsKey, configItemsValue := range configItems {
		for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
			field := item.Value.(*_fieldListElem)
			// populate from map keys
			if doFieldNameMatches(configItemsKey, field) {
				validatorName := field.element.Tag.Get("validator")
				if len(validatorName) > 0 {
					validatedValue, err := _fieldsValidators[validatorName](reflect.ValueOf(configItemsValue), field.name)
					if err == nil {
						if err := setFieldValue(field, validatedValue); err != nil {
							return err
						}
					} else {
						return err
					}
				} else {
					switch field.elementValue.Kind() {
					case reflect.String:
						if err := setFieldValue(field, configItemsValue); err != nil {
							return err
						}
					case reflect.Bool:
						v, err := strconv.ParseBool(configItemsValue)
						if err != nil {
							return err
						}
						if err := setFieldValue(field, v); err != nil {
							return err
						}
					case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
						v, err := strconv.Atoi(configItemsValue)
						if err != nil {
							return err
						}
						if err := setFieldValue(field, v); err != nil {
							return err
						}
					default:
						common.Odl.Debug("Type not supported")
					}
				}
				break
			}
		}
	}
	return nil
}

// loadFromNode reads configuration values from name-value descriptor nodes.
// Node names matching an ns_name field tag use the shared string conversion
// and validation logic.
func (config *OracleDriverConfig) loadFromNode(root *Node) error {
	if root == nil {
		return common.NewOracleError(oracleErrors.NamingContextError, nil, "", "root")
	}
	return config.loadNodeValues(root)
}

// loadNodeValues recursively visits the descriptor tree and assigns leaf values
// whose names match a configuration field's ns_name tag or declared alias.
func (config *OracleDriverConfig) loadNodeValues(node *Node) error {
	if len(node.Children) == 0 {
		for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
			field := item.Value.(*_fieldListElem)
			if doFieldNSNameMatches(node.Name, field) {
				if err := setFieldValueFromString(field, node.Value); err != nil {
					return common.NewOracleError(oracleErrors.NamingContextError, err, node.Value, node.Name)
				}
				break
			}
		}
	}

	for i := range node.Children {
		if err := config.loadNodeValues(&node.Children[i]); err != nil {
			return err
		}
	}
	return nil
}

// implements Stringer intterface
func (config OracleDriverConfig) String() string {
	return toString(&config)
}

// loadFromEnviron assigns configuration item value from values found in current process environment.
// For each configuration field, the corresponding environment variable is checked for assigned value.
// If the variable is mapped to a value, it is applied to the field.
// A dotted configuration key is mapped to upper case variable name separated by '_'
// ex: foo.bar is mapped to FOO_BAR
// error: if environment value did not pass validator (if any) checks.
func (config *OracleDriverConfig) loadFromEnviron() error {
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		// populate from env
		if ev, ok := os.LookupEnv(_getEnvironmentVarName(field.name)); ok {
			validatorName := field.element.Tag.Get("validator")
			if len(validatorName) > 0 {
				validatedValue, err := _fieldsValidators[validatorName](reflect.ValueOf(ev), field.name)
				if err == nil {
					if err := setFieldValue(field, validatedValue); err != nil {
						return err
					}
				} else {
					return err
				}
			} else {
				switch field.elementValue.Kind() {
				case reflect.String:
					if err := setFieldValue(field, ev); err != nil {
						return err
					}
				case reflect.Bool:
					v, err := strconv.ParseBool(ev)
					if err != nil {
						return err
					} else {
						if err := setFieldValue(field, v); err != nil {
							return err
						}
					}
				case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
					v, err := strconv.Atoi(ev)
					if err != nil {
						return err
					}
					if err := setFieldValue(field, v); err != nil {
						return err
					}
				default:
					common.Odl.Debug("Type not supported")
				}
			}
		}

	}
	return nil
}

// _getEnvironmentVarName maps a configuration item name to an environment variable name.
// ex : a.b.c is mapped to A_B_C
func _getEnvironmentVarName(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, ".", "_"))

}

type _fieldListElem struct {
	name         string              // field fully qualified name ex oracle.go.Language
	element      reflect.StructField // field reference within OracleDriverConfig struct
	elementValue reflect.Value       // field value
	nsNameUpper  string              // uppercase Oracle Net name, when one is defined
}

func shouldExpandConfigurationField(field *_fieldListElem) bool {
	return field.element.Type.Kind() == reflect.Struct &&
		len(field.element.Tag.Get("isConfigGroup")) != 0
}

func setFieldValueFromString(field *_fieldListElem, value string) error {
	validatorName := field.element.Tag.Get("validator")
	if len(validatorName) > 0 {
		validatedValue, err := _fieldsValidators[validatorName](reflect.ValueOf(value), field.name)
		if err != nil {
			return err
		}
		return setFieldValue(field, validatedValue)
	}

	switch field.elementValue.Kind() {
	case reflect.String:
		return setFieldValue(field, value)
	case reflect.Bool:
		v, err := strconv.ParseBool(value)
		if err != nil {
			return err
		}
		return setFieldValue(field, v)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v, err := strconv.Atoi(value)
		if err != nil {
			return err
		}
		return setFieldValue(field, v)
	case reflect.Float32, reflect.Float64:
		v, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return err
		}
		return setFieldValue(field, v)
	default:
		common.Odl.Debug("Type not supported")
		return nil
	}
}

func setFieldValue(field *_fieldListElem, value any) error {
	if !field.elementValue.CanSet() {
		return common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil, value, field.name, "settable field")
	}

	targetType := field.elementValue.Type()
	valueToSet := reflect.ValueOf(value)
	if !valueToSet.IsValid() {
		return common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil, value, field.name, targetType.String())
	}
	if valueToSet.Type().AssignableTo(targetType) {
		field.elementValue.Set(valueToSet)
		return nil
	}
	if valueToSet.Type().ConvertibleTo(targetType) {
		field.elementValue.Set(valueToSet.Convert(targetType))
		return nil
	}
	return common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil, value, field.name, targetType.String())
}

func init() {

	_allFlags = make(map[string]bool)

	// assign validators funcs
	_fieldsValidators = make(map[string]validatorFunc)
	_fieldsValidators["validateBoolean"] = validateBooleanValue
	_fieldsValidators["validateLogonMode"] = validateLogonModeValue
	_fieldsValidators["validateLanguage"] = validateLanguage
	_fieldsValidators["validateZeroOrPositive"] = validateZeroOrPositive
	_fieldsValidators["validateDurationString"] = validateDurationString
	_fieldsValidators["validateDurationSeconds"] = validateDurationSeconds
	_fieldsValidators["validateStringList"] = validateStringList
	_fieldsValidators["validateCompressionLevels"] = validateCompressionLevels
	_fieldsValidators["validateLoggingLevel"] = validateLoggingLevel
	_fieldsValidators["validateUserName"] = validateUserName
	_fieldsValidators["validateServerType"] = validateServerType
	_fieldsValidators["validatePort"] = validatePort
	_fieldsValidators["validateProtocol"] = validateProtocol
	_fieldsValidators["validateHost"] = validateHost
	_fieldsValidators["validateRetryCount"] = validateRetryCount
	_fieldsValidators["validateTokenAuth"] = validateTokenAuth
	_fieldsValidators["validateTokenLocation"] = validateTokenLocation

	// populates flags for each driver config items
	NewOracleDriverConfig().populateFlags()
	NewOracleLoggingConfig().populateFlags()

	// populate flag for user configuration

	// populate flag for user configuration
	flag.BoolFunc("oracledb-config-help", "Display all Oracle driver flags", func(string) error {
		io.WriteString(flag.CommandLine.Output(), "Oracle driver properties:\n\n")
		flag.VisitAll(func(vf *flag.Flag) {
			if _, ok := _allFlags[vf.Name]; ok {
				if len(vf.DefValue) > 0 {
					io.WriteString(flag.CommandLine.Output(),
						fmt.Sprintf("%s\n",
							vf.Name,
						))
					if len(vf.Usage) > 0 {
						io.WriteString(flag.CommandLine.Output(),
							fmt.Sprintf("  %s\n", vf.Usage))
					}
				} else {
					io.WriteString(flag.CommandLine.Output(),
						fmt.Sprintf("%s (default=%s)\n",
							vf.Name, vf.DefValue,
						))
					if len(vf.Usage) > 0 {
						io.WriteString(flag.CommandLine.Output(),
							fmt.Sprintf("  %s\n", vf.Usage))
					}
				}
			}
		})

		return nil
	})

}

func (config *OracleDriverConfig) AssignFromEnv() error {
	return config.loadFromEnviron()
}

func (config *OracleDriverConfig) AssignFromFlags() error {
	if !flag.Parsed() {
		flag.Parse()
	}
	return config.loadFromFlags()
}

// AssignFromMap assigns values whose keys match declared configuration fields.
// Unmatched entries are ignored.
//
// Input:
//   - items: configuration names and string values to assign.
//
// Output:
//   - error: validation or conversion failure for a matched field value.
func (config *OracleDriverConfig) AssignFromMap(items map[string]string) error {
	return config.loadFromMap(items)
}

// QueryStringToMap converts a query string (key1=value1&key2=value2&...)
// to a key/value map
// returns :
//   - the key/valeu map. map keys are normalized to lower-case, map values are unquoted if needed.
//   - the error if parsing has failed
func QueryStringToMap(s string) (map[string]string, error) {
	result := make(map[string]string)
	queryParts := strings.Split(s, "&")
	for _, part := range queryParts {
		keyValuePair := strings.SplitN(part, "=", 2)
		if len(keyValuePair) != 2 {
			return nil, common.NewOracleError(oracleErrors.NamingParseFailed, fmt.Errorf("error parsing connection property [%s]", part))
		} else {
			// Strip a single pair of wrapping double quotes, but preserve whitespace
			// inside them.
			unquotedVal := strings.TrimSpace(keyValuePair[1])
			if len(unquotedVal) >= 2 && unquotedVal[0] == '"' && unquotedVal[len(unquotedVal)-1] == '"' {
				unquotedVal = unquotedVal[1 : len(unquotedVal)-1]
			}
			result[strings.ToLower((strings.TrimSpace(keyValuePair[0])))] = unquotedVal
		}
	}
	return result, nil
}

// Validate runs validators on configuration fields
// error : of validation has failed.
func (config *OracleDriverConfig) Validate() error {
	for item := config._allConfigurationField.Front(); item != nil; item = item.Next() {
		field := item.Value.(*_fieldListElem)
		validatorName := field.element.Tag.Get("validator")
		if len(validatorName) != 0 {
			validatedValue, err := _fieldsValidators[validatorName](field.elementValue, field.name)
			if err != nil {
				return err
			}
			if err := setFieldValue(field, validatedValue); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateServerType parses a string to a valid remote server process type
// parameters:
//   - key : property key to be parsed
//   - value : property value
//
// error:
//   - value is not assignable to string
//   - parsing has failed
func validateServerType(value reflect.Value, valueName string) (any, error) {
	if value.Kind() == reflect.String {
		sType := strings.ToUpper(strings.TrimSpace(value.String()))
		if sType == "" || sType == common.ServerTypeShared || sType == common.ServerTypeDedicated || sType == common.ServerTypePooled {
			return sType, nil
		}
	}
	return nil, common.NewOracleError(
		oracleErrors.InvalidConnectionParameter,
		nil,
		value,
		valueName,
		[]string{common.ServerTypeShared, common.ServerTypeDedicated, common.ServerTypePooled})
}

// validateUserName validator for username.
// Return a trimmed version of the string
// errors:
//   - value is not assignable to a string
func validateUserName(value reflect.Value, valueName string) (any, error) {
	if value.Kind() == reflect.String {
		return strings.TrimSpace(value.String()), nil
	}
	return nil, common.NewOracleError(
		oracleErrors.InvalidConnectionParameter,
		nil,
		value,
		valueName, "not string user name",
	)
}

// validateLoggingLevel validator for logging level.
// Tries to parse the value with slog.Level.UnmarshalText
// errors:
//   - value is not assignable to a string
//   - string value cannot be parsed as a logging level
func validateLoggingLevel(value reflect.Value, valueName string) (any, error) {
	if value.Kind() == reflect.String {
		if len(value.String()) != 0 {
			switch strings.ToUpper(value.String()) {
			case "FINEST":
				return slog.Level(-16).String(), nil
			case "FINE":
				return slog.Level(-8).String(), nil
			}
			var l slog.Level
			if err := l.UnmarshalText([]byte(value.String())); err == nil {
				return l.String(), nil
			} else {
				return nil, common.NewOracleError(
					oracleErrors.InvalidConnectionParameter,
					nil,
					value,
					valueName, "valid logger level name",
				)
			}
		}
		return slog.LevelError.String(), nil
	}
	return nil, common.NewOracleError(
		oracleErrors.InvalidConnectionParameter,
		nil,
		value,
		valueName, "valid logging level name",
	)
}

// validateZeroOrPositive validates that a value is a positive, non-zero integer.
// errors:
//   - the value is not assignable to an int
//   - the integer value is less than or equal to zero
func validateZeroOrPositive(value reflect.Value, valueName string) (any, error) {
	switch value.Kind() {
	case reflect.String:
		parsedValue, err := strconv.ParseInt(strings.TrimSpace(value.String()), 10, 64)
		if err != nil || parsedValue < 0 {
			return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
				value.String(),
				valueName,
				[]string{"int64"})
		}
		return parsedValue, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if value.Int() < 0 {
			return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
				value.Int(),
				valueName,
				"positive integer")
		}
		return value.Int(), nil
	default:
		common.Odl.Debug("Type not supported")
		return nil, common.NewOracleError(
			oracleErrors.InvalidConnectionParameter,
			errors.ErrUnsupported,
			value.String(),
			valueName,
			[]string{"int64"})

	}
}

// validatePort validates a TCP listener port and returns it as an int.
//
// Input:
//   - value: decimal port text or an integer value.
//   - valueName: configuration or descriptor field name used in errors.
//
// Output:
//   - any: the validated port as an int.
//   - error: non-nil unless the value is an integer from 1 through 65535.
func validatePort(value reflect.Value, valueName string) (any, error) {
	var port int64
	switch value.Kind() {
	case reflect.String:
		parsed, err := strconv.ParseInt(strings.TrimSpace(value.String()), 10, 32)
		if err != nil {
			return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, err,
				value.String(), valueName, "integer from 1 through 65535")
		}
		port = parsed
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		port = value.Int()
	default:
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			value, valueName, "integer from 1 through 65535")
	}
	if port < 1 || port > 65535 {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			strconv.Itoa(int(port)), valueName, "integer from 1 through 65535")
	}
	return int(port), nil
}

// validateRetryCount parses a retry count and normalizes negative values to 0.
//
// Input:
//   - value: decimal retry-count text or an integer value.
//   - valueName: configuration or descriptor field name used in errors.
//
// Output:
//   - any: the retry count as a non-negative int.
//   - error: non-nil when the value cannot be parsed as an integer.
func validateRetryCount(value reflect.Value, valueName string) (any, error) {
	var retryCount int64
	switch value.Kind() {
	case reflect.String:
		parsed, err := strconv.Atoi(strings.TrimSpace(value.String()))
		if err != nil {
			return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, err,
				value.String(), valueName, "integer")
		}
		retryCount = int64(parsed)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		retryCount = value.Int()
	default:
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			value, valueName, "integer")
	}
	if retryCount < 0 {
		retryCount = 0
	}
	return int(retryCount), nil
}

// validateProtocol normalizes supported Oracle Net protocols.
//
// Input:
//   - value: a protocol string or a driver protocol value.
//   - valueName: configuration or descriptor field name used in errors.
//
// Output:
//   - any: the normalized TCP or TCPS protocol.
//   - error: non-nil when the value is not TCP or TCPS.
func validateProtocol(value reflect.Value, valueName string) (any, error) {
	var protocol driverCommon.Protocol
	switch value.Kind() {
	case reflect.String:
		normalized, err := driverCommon.NormalizeProtocol(value.String())
		if err != nil {
			return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, err,
				value.String(), valueName, "TCP or TCPS")
		}
		protocol = normalized
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		protocol = driverCommon.Protocol(value.Int())
		if protocol.String() == "" {
			return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
				value.Int(), valueName, "TCP or TCPS")
		}
	default:
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			value, valueName, "TCP or TCPS")
	}
	return protocol, nil
}

// validateHost trims and checks a database listener hostname.
//
// Input:
//   - value: host text to validate.
//   - valueName: configuration or descriptor field name used in errors.
//
// Output:
//   - any: the trimmed host string.
//   - error: non-nil when the host is empty or not a string.
func validateHost(value reflect.Value, valueName string) (any, error) {
	if value.Kind() != reflect.String {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			value, valueName, "non-empty host")
	}
	host := strings.TrimSpace(value.String())
	if host == "" {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			host, valueName, "non-empty host")
	}
	return host, nil
}

// validateTaggedConfigurationStruct applies declared defaults and validators
// to fields of a configuration value. Field tags remain the source of truth
// for which settings are normalized and how.
//
// Input:
//   - value: non-nil pointer to a struct whose field tags declare validators
//     and optional defaults.
//
// Output:
//   - error: invalid value, unknown validator, or incompatible validator result.
func validateTaggedConfigurationStruct(value any) error {
	structValue := reflect.ValueOf(value)
	if !structValue.IsValid() || structValue.Kind() != reflect.Ptr || structValue.IsNil() || structValue.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("configuration validation requires a non-nil pointer to a struct")
	}
	structValue = structValue.Elem()
	for index := 0; index < structValue.NumField(); index++ {
		fieldInfo := structValue.Type().Field(index)
		validatorName := fieldInfo.Tag.Get("validator")
		if validatorName == "" {
			continue
		}
		validator, ok := _fieldsValidators[validatorName]
		if !ok {
			return fmt.Errorf("unknown configuration validator %q on %s", validatorName, fieldInfo.Name)
		}
		field := structValue.Field(index)
		valueName := strings.ToUpper(strings.TrimSpace(fieldInfo.Tag.Get("ns_name")))
		if valueName == "" {
			valueName = fieldInfo.Name
		}
		if field.Kind() == reflect.Ptr {
			if field.IsNil() {
				if fieldInfo.Tag.Get("default") == "" {
					continue
				}
				field.Set(reflect.New(field.Type().Elem()))
			}
			field = field.Elem()
		}
		if field.IsZero() {
			if defaultValue := fieldInfo.Tag.Get("default"); defaultValue != "" {
				defaultResult, err := validator(reflect.ValueOf(defaultValue), valueName)
				if err != nil {
					return err
				}
				if err := setReflectedField(field, defaultResult); err != nil {
					return err
				}
			}
		}
		validated, err := validator(field, valueName)
		if err != nil {
			return err
		}
		if err := setReflectedField(field, validated); err != nil {
			return err
		}
	}
	return nil
}

// setReflectedField stores a validator result in a settable field when its
// type is assignable or convertible to the field type.
//
// Input:
//   - field: settable configuration field to update.
//   - value: validator result to assign.
//
// Output:
//   - error: field cannot be set or the result is incompatible with its type.
func setReflectedField(field reflect.Value, value any) error {
	if !field.CanSet() {
		return fmt.Errorf("configuration field %s is not settable", field.Type())
	}
	result := reflect.ValueOf(value)
	if !result.IsValid() {
		return fmt.Errorf("configuration validator returned no value for %s", field.Type())
	}
	if result.Type().AssignableTo(field.Type()) {
		field.Set(result)
		return nil
	}
	if result.Type().ConvertibleTo(field.Type()) {
		field.Set(result.Convert(field.Type()))
		return nil
	}
	return fmt.Errorf("configuration validator returned %s for field type %s", result.Type(), field.Type())
}

// validateDurationString parses a duration string and returns its canonical
// Go duration representation for storage in configuration metadata.
//
// Input:
//   - value: string value using Oracle Net or Go duration syntax; an empty
//     string means the option is unset.
//   - valueName: configuration field name used in validation errors.
//
// Output:
//   - any: canonical duration string, or an empty string when unset.
//   - error: value is not a valid non-negative duration.
func validateDurationString(value reflect.Value, valueName string) (any, error) {
	if value.Kind() != reflect.String {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			value, valueName, "duration string")
	}
	raw := strings.TrimSpace(value.String())
	if raw == "" {
		return "", nil
	}
	duration, err := parseDescriptorDuration(raw)
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, err,
			raw, valueName, "non-negative duration")
	}
	return duration.String(), nil
}

// validateDurationSeconds accepts a duration string or integer seconds and
// stores the result as whole seconds in an integer configuration field.
//
// Input:
//   - value: duration string or integer seconds.
//   - valueName: configuration field name used in validation errors.
//
// Output:
//   - any: integer seconds, rounding positive fractional seconds upward.
//   - error: value is invalid, negative, or has an unsupported type.
func validateDurationSeconds(value reflect.Value, valueName string) (any, error) {
	if value.Kind() >= reflect.Int && value.Kind() <= reflect.Int64 {
		seconds := value.Int()
		if seconds < 0 {
			return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
				seconds, valueName, "non-negative duration")
		}
		return int(seconds), nil
	}
	if value.Kind() != reflect.String {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			value, valueName, "duration string or seconds")
	}
	duration, err := parseDescriptorDuration(value.String())
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, err,
			value.String(), valueName, "non-negative duration")
	}
	seconds := int(duration / time.Second)
	if duration%time.Second != 0 {
		seconds++
	}
	return seconds, nil
}

// validateStringList trims comma-separated list items and returns their
// normalized comma-separated representation.
//
// Input:
//   - value: comma-separated string to normalize.
//   - valueName: configuration field name used in validation errors.
//
// Output:
//   - any: normalized comma-separated string with empty items removed.
//   - error: value is not a string.
func validateStringList(value reflect.Value, valueName string) (any, error) {
	if value.Kind() != reflect.String {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			value, valueName, "string list")
	}
	return strings.Join(parseStringList(value.String()), ","), nil
}

// validateCompressionLevels normalizes a comma-separated Oracle Net compression
// level list and accepts only low or high.
//
// Input:
//   - value: comma-separated compression levels.
//   - valueName: configuration field name used in validation errors.
//
// Output:
//   - any: normalized comma-separated levels in lower case.
//   - error: value is not a string or contains a level other than low or high.
func validateCompressionLevels(value reflect.Value, valueName string) (any, error) {
	if value.Kind() != reflect.String {
		return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
			value, valueName, []string{"low", "high"})
	}
	levels := parseStringList(value.String())
	for index, level := range levels {
		levels[index] = strings.ToLower(level)
		if levels[index] != "low" && levels[index] != "high" {
			return nil, common.NewOracleError(oracleErrors.InvalidConnectionParameter, nil,
				level, valueName, []string{"low", "high"})
		}
	}
	return strings.Join(levels, ","), nil
}

// parseStringList splits a comma-separated string and trims its non-empty items.
//
// Input:
//   - value: comma-separated string to parse.
//
// Output:
//   - []string: non-empty list items in their original order.
func parseStringList(value string) []string {
	var result []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

var _languageTagType = reflect.TypeOf(language.Tag{})

// validateLanguage parses a string to a valid language name
// the value is parse using language.Parse() method.
// parameters:
//   - key : property key to be parsed
//   - value : property value
//
// error:
//   - value is not assignable to string
//   - parsing has failed
func validateLanguage(value reflect.Value, valueName string) (any, error) {
	var lang language.Tag
	var err error
	if value.Kind() == reflect.String {
		if len(value.String()) != 0 {
			lang, err = language.Parse(value.String())
			if err != nil {
				common.Odl.Debug(fmt.Sprintf("Error parsing connection property [%s], value [%s]", valueName, value))
			} else {
				return lang, nil
			}
		}
	}
	// is it already a Tag ?
	if value.IsValid() && value.Type() == _languageTagType {
		return value.Interface(), nil
	}

	return language.Tag{}, common.NewOracleError(
		oracleErrors.InvalidConnectionParameter,
		nil,
		value,
		valueName, "a language tag",
	)
}

// validateLogonModeValue validator for logon mode value.
// errors:
//   - value is not assignable to a string
//   - string value cannot be parsed as a LogonMode
func validateLogonModeValue(value reflect.Value, valueName string) (any, error) {
	if value.Kind() == reflect.String {
		if len(value.String()) == 0 {
			return "", nil
		}
		mode, err := common.GetLogonModeFromString(value.String())
		if err == nil {
			return mode.String(), nil
		}
		return nil, err
	}
	return nil, common.NewOracleError(
		oracleErrors.InvalidConnectionParameter,
		nil,
		value,
		valueName,
		[]string{common.KpzLogonSysdba.String(), common.KpzLogonSysoper.String()},
	)
}

var acceptedTokenAuthValues = []string{"OCI_TOKEN", "OAUTH"}

// validateTokenAuth accepts supported token authentication mechanisms.
// An empty value means token authentication was not configured.
func validateTokenAuth(value reflect.Value, valueName string) (any, error) {
	if value.Kind() == reflect.String {
		tokenAuth := value.String()
		if tokenAuth == "" {
			return "", nil
		}
		for _, acceptedValue := range acceptedTokenAuthValues {
			if strings.EqualFold(tokenAuth, acceptedValue) {
				return tokenAuth, nil
			}
		}
	}

	return nil, common.NewOracleError(
		oracleErrors.InvalidConnectionParameter,
		nil,
		value,
		valueName,
		acceptedTokenAuthValues,
	)
}

// validateTokenLocation verifies that configured token material currently
// resolves to a regular file or directory. An empty value means it is unset.
func validateTokenLocation(value reflect.Value, valueName string) (any, error) {
	if value.Kind() != reflect.String {
		return nil, common.NewOracleError(
			oracleErrors.InvalidConnectionParameter,
			nil,
			value,
			valueName,
			"an existing regular file or directory",
		)
	}

	tokenLocation := value.String()
	if tokenLocation == "" {
		return "", nil
	}

	fileInfo, err := os.Stat(tokenLocation)
	if err == nil && (fileInfo.IsDir() || fileInfo.Mode().IsRegular()) {
		return tokenLocation, nil
	}

	return nil, common.NewOracleError(
		oracleErrors.InvalidConnectionParameter,
		err,
		tokenLocation,
		valueName,
		"an existing regular file or directory",
	)
}

// validateBooleanValue normalizes a string property value into a
// boolean. Empty or whitespace-only values resolve to false, and any value
// other than "true" or "false" results in an error.
func validateBooleanValue(value reflect.Value, valueName string) (any, error) {
	if value.Kind() == reflect.Bool {
		// nothing to do
		return value.Bool(), nil
	}
	if value.Kind() == reflect.String {
		valueToUse := value.String()
		if len(strings.TrimSpace(valueToUse)) == 0 {
			return false, nil
		}
		switch strings.ToLower(strings.TrimSpace(valueToUse)) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		default:
			return false, common.NewOracleError(
				oracleErrors.InvalidConnectionParameter,
				nil,
				valueToUse,
				valueName,
				[]string{"true", "false"},
			)
		}
	}
	return nil, common.NewOracleError(
		oracleErrors.InvalidConnectionParameter,
		nil,
		value,
		valueName,
		[]string{"true", "false"},
	)
}
