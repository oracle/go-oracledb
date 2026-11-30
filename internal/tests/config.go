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
package tests

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Version stores a database version as three numeric parts.
type Version struct {
	Major int
	Minor int
	Micro int
}

func (v *Version) UnmarshalJSON(data []byte) error {
	var dotted string
	if err := json.Unmarshal(data, &dotted); err != nil {
		return err
	}

	parts := strings.Split(dotted, ".")
	if len(parts) != 3 {
		return fmt.Errorf("version must contain three dot-separated fields, got %q", dotted)
	}

	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return fmt.Errorf("invalid major version: %w", err)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return fmt.Errorf("invalid minor version: %w", err)
	}
	micro, err := strconv.Atoi(parts[2])
	if err != nil {
		return fmt.Errorf("invalid patch version: %w", err)
	}
	v.Major = major
	v.Minor = minor
	v.Micro = micro
	return nil
}

// TestConfig represents one database test configuration entry.
type TestConfig struct {
	ConfigName      string  `json:"config_name"`
	DatabaseVersion Version `json:"database_version"`
	Enabled         bool
	Stress          *StressConfig `json:"stress,omitempty"`

	Driver struct {
		Name string
	}

	Database struct {
		ServiceName    string
		SIDName        string `json:",omitempty"`
		InstanceName   string `json:",omitempty"`
		Port           int16
		Host           string
		Protocol       string
		ServerType     string `json:",omitempty"`
		HTTPSProxy     string `json:",omitempty"`
		HTTPSProxyPort int16  `json:",omitempty"`
	}

	Credentials struct {
		Username  string
		Password  string
		LogonMode string
	}

	Security struct {
		WalletLocation      string `json:"wallet_location,omitempty"`
		SslServerDnMatch    string `json:"ssl_server_dn_match,omitempty"`
		SslServerCertDn     string `json:"ssl_server_cert_dn,omitempty"`
		SslAllowWeakDnMatch string `json:"ssl_allow_weak_dn_match,omitempty"`
	}

	ConnectionProperties struct {
		StrictNullValueHandling string `json:"oracle.go.StrictNullValueHandling"`
	}
}

// StressConfig is optional so existing database configurations remain valid.
type StressConfig struct {
	ResourceRetention   *ResourceRetentionConfig   `json:"resource_retention,omitempty"`
	ConnectionLifecycle *ConnectionLifecycleConfig `json:"connection_lifecycle,omitempty"`
}

// ConnectionLifecycleProfile returns the configured workload or a short
// fixed-count run when the database configuration omits this profile.
func (c *StressConfig) ConnectionLifecycleProfile() ConnectionLifecycleConfig {
	if c != nil && c.ConnectionLifecycle != nil {
		return *c.ConnectionLifecycle
	}
	profiles := false
	return ConnectionLifecycleConfig{
		Workers: 4, CyclesPerWorker: 16, Timeout: "1m",
		OperationTimeout: "15s", DiagnosticProfiles: &profiles,
	}
}

// ResourceRetentionProfile returns the configured workload or a short
// DUAL workload when the database configuration omits this profile.
func (c *StressConfig) ResourceRetentionProfile() ResourceRetentionConfig {
	if c != nil && c.ResourceRetention != nil {
		return *c.ResourceRetention
	}
	return ResourceRetentionConfig{
		Workers: 4, TotalOperations: 256, MaxOpenConnections: 4,
		Timeout: "1m", OperationTimeout: "15s",
	}
}

// ConnectionLifecycleConfig describes one manual direct-connection stress run.
// Each cycle constructs a fresh connector. Choose a fixed count for smoke
// validation or a duration for a continuous network soak.
type ConnectionLifecycleConfig struct {
	Workers            int    `json:"workers"`
	CyclesPerWorker    int    `json:"cycles_per_worker,omitempty"`
	Duration           string `json:"duration,omitempty"`
	Timeout            string `json:"timeout"`
	OperationTimeout   string `json:"operation_timeout,omitempty"`
	SampleInterval     string `json:"sample_interval,omitempty"`
	OutputDirectory    string `json:"output_directory,omitempty"`
	DiagnosticProfiles *bool  `json:"diagnostic_profiles,omitempty"`
}

func (c ConnectionLifecycleConfig) Normalized() ConnectionLifecycleConfig {
	if c.OperationTimeout == "" {
		c.OperationTimeout = "2m"
	}
	if c.SampleInterval == "" {
		c.SampleInterval = "1m"
	}
	if c.OutputDirectory == "" {
		c.OutputDirectory = "stress-results"
	}
	return c
}

func (c ConnectionLifecycleConfig) ProfilesEnabled() bool {
	return c.DiagnosticProfiles == nil || *c.DiagnosticProfiles
}

func (c ConnectionLifecycleConfig) Validate() error {
	if c.Workers <= 0 {
		return fmt.Errorf("workers must be positive")
	}
	if c.Duration == "" && c.CyclesPerWorker <= 0 {
		return fmt.Errorf("cycles_per_worker must be positive")
	}
	if c.Duration != "" && c.CyclesPerWorker != 0 {
		return fmt.Errorf("duration and cycles_per_worker are mutually exclusive")
	}
	if c.CyclesPerWorker > 0 && c.Workers > math.MaxInt/c.CyclesPerWorker {
		return fmt.Errorf("workers multiplied by cycles_per_worker overflows int")
	}
	timeout, err := time.ParseDuration(c.Timeout)
	if err != nil || timeout <= 0 {
		return fmt.Errorf("timeout must be a positive Go duration, got %q", c.Timeout)
	}
	n := c.Normalized()
	operation, err := time.ParseDuration(n.OperationTimeout)
	if err != nil || operation <= 0 {
		return fmt.Errorf("operation_timeout must be a positive Go duration")
	}
	if sample, err := time.ParseDuration(n.SampleInterval); err != nil || sample <= 0 {
		return fmt.Errorf("sample_interval must be a positive Go duration")
	}
	if strings.TrimSpace(n.OutputDirectory) == "" {
		return fmt.Errorf("output_directory must not be blank")
	}
	if c.Duration != "" {
		duration, err := time.ParseDuration(c.Duration)
		if err != nil || duration <= 0 {
			return fmt.Errorf("duration must be a positive Go duration")
		}
		// The margin covers warm-up, final drain, profiles and external observation.
		// Subtraction avoids overflow for very large Go durations.
		if timeout <= duration || timeout-duration <= 15*time.Minute || operation >= timeout-duration-15*time.Minute {
			return fmt.Errorf("timeout must exceed duration by operation_timeout plus 15m")
		}
	}
	return nil
}

// ResourceRetentionConfig describes one manual concurrent SELECT workload.
// Workload fields are required when this section is supplied. Omitting the
// optional memory target leaves the current Go-runtime setting unchanged.
// A supplied target is soft, not a hard process-memory cap.
type ResourceRetentionConfig struct {
	Workers            int    `json:"workers"`
	TotalOperations    int    `json:"total_operations"`
	MaxOpenConnections int    `json:"max_open_connections"`
	Timeout            string `json:"timeout"`
	MemoryLimitMiB     *int64 `json:"memory_limit_mib,omitempty"`
	Workload           string `json:"workload,omitempty"`
	FixtureSchema      string `json:"fixture_schema,omitempty"`
	RowsPerQuery       int    `json:"rows_per_query,omitempty"`
	Duration           string `json:"duration,omitempty"`
	OperationTimeout   string `json:"operation_timeout,omitempty"`
	SampleInterval     string `json:"sample_interval,omitempty"`
	CheckpointInterval string `json:"checkpoint_interval,omitempty"`
	OutputDirectory    string `json:"output_directory,omitempty"`
	DiagnosticProfiles bool   `json:"diagnostic_profiles,omitempty"`
}

// Normalized returns a value copy; it never changes the selected JSON entry.
func (c ResourceRetentionConfig) Normalized() ResourceRetentionConfig {
	if c.Workload == "" {
		c.Workload = "select_dual"
	}
	if c.RowsPerQuery == 0 {
		c.RowsPerQuery = 300
	}
	if c.OperationTimeout == "" {
		c.OperationTimeout = "30m"
	}
	if c.SampleInterval == "" {
		c.SampleInterval = "60s"
	}
	if c.CheckpointInterval == "" {
		c.CheckpointInterval = "1h"
	}
	if c.OutputDirectory == "" {
		c.OutputDirectory = "stress-results"
	}
	return c
}

var stressSchemaIdentifier = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,29}$`)

func (c ResourceRetentionConfig) Validate() error {
	if c.Workers <= 0 {
		return fmt.Errorf("workers must be positive")
	}
	if c.Duration == "" && c.TotalOperations < c.Workers {
		return fmt.Errorf("total_operations must be at least workers")
	}
	if c.Duration != "" && c.TotalOperations != 0 {
		return fmt.Errorf("duration and total_operations are mutually exclusive")
	}
	if c.MaxOpenConnections <= 0 || c.MaxOpenConnections > c.Workers {
		return fmt.Errorf("max_open_connections must be positive and no greater than workers")
	}
	if duration, err := time.ParseDuration(c.Timeout); err != nil || duration <= 0 {
		return fmt.Errorf("timeout must be a positive Go duration, got %q", c.Timeout)
	}
	if c.MemoryLimitMiB != nil && (*c.MemoryLimitMiB <= 0 || *c.MemoryLimitMiB > math.MaxInt64/(1<<20)) {
		return fmt.Errorf("memory_limit_mib must be positive and fit in int64 bytes")
	}
	n := c.Normalized()
	switch n.Workload {
	case "select_dual", "complex_select", "lob_select", "json_select", "prepared_select", "transaction_commit", "transaction_rollback", "connection_checkout", "mixed":
	default:
		return fmt.Errorf("unknown workload %q", n.Workload)
	}
	if c.FixtureSchema != "" && !stressSchemaIdentifier.MatchString(c.FixtureSchema) {
		return fmt.Errorf("fixture_schema must be an ordinary Oracle identifier of at most 30 characters")
	}
	if n.Workload != "select_dual" && (n.RowsPerQuery < 300 || n.RowsPerQuery > 512) {
		return fmt.Errorf("rows_per_query must be between 300 and 512")
	}
	for name, value := range map[string]string{"operation_timeout": n.OperationTimeout, "sample_interval": n.SampleInterval, "checkpoint_interval": n.CheckpointInterval} {
		if d, err := time.ParseDuration(value); err != nil || d <= 0 {
			return fmt.Errorf("%s must be a positive Go duration", name)
		}
	}
	if c.Duration != "" {
		duration, err := time.ParseDuration(c.Duration)
		if err != nil || duration <= 0 {
			return fmt.Errorf("duration must be a positive Go duration")
		}
		timeout, _ := time.ParseDuration(c.Timeout)
		operation, _ := time.ParseDuration(n.OperationTimeout)
		// Subtraction avoids overflow when very large durations are supplied.
		if timeout <= duration || timeout-duration < 15*time.Minute || operation > timeout-duration-15*time.Minute {
			return fmt.Errorf("timeout must exceed duration by operation_timeout plus 15m")
		}
	}
	return nil
}

func (c *StressConfig) clone() *StressConfig {
	if c == nil {
		return nil
	}
	copy := *c
	if c.ResourceRetention != nil {
		retention := *c.ResourceRetention
		if retention.MemoryLimitMiB != nil {
			limit := *retention.MemoryLimitMiB
			retention.MemoryLimitMiB = &limit
		}
		copy.ResourceRetention = &retention
	}
	if c.ConnectionLifecycle != nil {
		lifecycle := *c.ConnectionLifecycle
		if lifecycle.DiagnosticProfiles != nil {
			profiles := *lifecycle.DiagnosticProfiles
			lifecycle.DiagnosticProfiles = &profiles
		}
		copy.ConnectionLifecycle = &lifecycle
	}
	return &copy
}

func assignStringIfNeeded(dst *string, src string) {
	if len(strings.TrimSpace(src)) > 0 {
		*dst = src
	}
}

func assignIntIfNeeded(dst *int16, src int16) {
	if src >= 0 {
		*dst = src
	}
}

func (t *TestConfig) Clone() *TestConfig {
	newOne := &TestConfig{}
	newOne.Driver.Name = t.Driver.Name
	newOne.Database.ServiceName = t.Database.ServiceName
	newOne.Database.SIDName = t.Database.SIDName
	newOne.Database.InstanceName = t.Database.InstanceName
	newOne.Database.Host = t.Database.Host
	newOne.Database.Port = t.Database.Port
	newOne.Database.Protocol = t.Database.Protocol
	newOne.Database.ServerType = t.Database.ServerType
	newOne.Database.HTTPSProxy = t.Database.HTTPSProxy
	newOne.Database.HTTPSProxyPort = t.Database.HTTPSProxyPort

	newOne.Credentials.Username = t.Credentials.Username
	newOne.Credentials.Password = t.Credentials.Password
	newOne.Credentials.LogonMode = t.Credentials.LogonMode

	newOne.Security = t.Security
	newOne.Stress = t.Stress.clone()

	return newOne
}

func (t *TestConfig) MergeWith(from *TestConfig) {
	// Merge stress workloads independently so overriding one profile does not
	// silently discard another. Clone to avoid aliasing source configuration.
	if from.Stress != nil && (from.Stress.ResourceRetention != nil || from.Stress.ConnectionLifecycle != nil) {
		copied := from.Stress.clone()
		if t.Stress == nil {
			t.Stress = &StressConfig{}
		}
		if copied.ResourceRetention != nil {
			t.Stress.ResourceRetention = copied.ResourceRetention
		}
		if copied.ConnectionLifecycle != nil {
			t.Stress.ConnectionLifecycle = copied.ConnectionLifecycle
		}
	}
	assignStringIfNeeded(&(t.Driver.Name), from.Driver.Name)

	assignStringIfNeeded(&(t.Database.ServiceName), from.Database.ServiceName)
	assignStringIfNeeded(&(t.Database.SIDName), from.Database.SIDName)
	assignStringIfNeeded(&(t.Database.InstanceName), from.Database.InstanceName)
	assignStringIfNeeded(&(t.Database.ServerType), from.Database.ServerType)
	assignIntIfNeeded(&(t.Database.Port), from.Database.Port)
	assignStringIfNeeded(&(t.Database.Host), from.Database.Protocol)
	assignStringIfNeeded(&(t.Database.Protocol), from.Database.Protocol)
	assignStringIfNeeded(&(t.Database.HTTPSProxy), from.Database.HTTPSProxy)
	assignIntIfNeeded(&(t.Database.HTTPSProxyPort), from.Database.HTTPSProxyPort)

	assignStringIfNeeded(&(t.Credentials.Username), from.Credentials.Username)
	assignStringIfNeeded(&(t.Credentials.Password), from.Credentials.Password)
	assignStringIfNeeded(&(t.Credentials.LogonMode), from.Credentials.LogonMode)

	assignStringIfNeeded(&(t.Security.WalletLocation), from.Security.WalletLocation)
	assignStringIfNeeded(&(t.Security.SslServerDnMatch), from.Security.SslServerDnMatch)
	assignStringIfNeeded(&(t.Security.SslServerCertDn), from.Security.SslServerCertDn)
	assignStringIfNeeded(&(t.Security.SslAllowWeakDnMatch), from.Security.SslAllowWeakDnMatch)
}

func (t *TestConfig) GetConnectionDSN() string {
	dsn := t.GetConnectionStringWithProperties(nil)
	s := strings.SplitN(dsn, "@", 2)
	return s[1]
}

func (t *TestConfig) GetConnectionString() string {
	return t.GetConnectionStringWithProperties(nil)
}

func (t *TestConfig) GetConnectionStringWithProperties(properties map[string]string) string {
	var b strings.Builder
	if properties != nil {
		for k, v := range properties {
			b.WriteString(fmt.Sprintf("(%s=%s)", k, v))
		}
	}
	res := fmt.Sprintf("%s/%s@(description=%s(address=(protocol=%s)(host=%s)(port=%d)",
		t.Credentials.Username,
		t.Credentials.Password,
		b.String(),
		t.Database.Protocol,
		t.Database.Host,
		t.Database.Port)

	var resC strings.Builder
	resC.WriteString(res)
	if t.Database.HTTPSProxy != "" {
		resC.WriteString(fmt.Sprintf("(https_proxy=%s)", t.Database.HTTPSProxy))
		if t.Database.HTTPSProxyPort != 0 {
			resC.WriteString(fmt.Sprintf("(https_proxy_port=%d)", t.Database.HTTPSProxyPort))
		}
	}
	resC.WriteString(")(connect_data=")
	if len(t.Database.ServiceName) > 0 {
		resC.WriteString(fmt.Sprintf("(service_name=%s)", t.Database.ServiceName))
		if len(t.Database.InstanceName) > 0 {
			resC.WriteString(fmt.Sprintf("(instance_name=%s)", t.Database.InstanceName))
		}
	} else if len(t.Database.SIDName) > 0 {
		resC.WriteString(fmt.Sprintf("(sid=%s)", t.Database.SIDName))
	}

	if len(t.Database.ServerType) > 0 {
		resC.WriteString(fmt.Sprintf("(server=%s)", t.Database.ServerType))
	}

	resC.WriteString(")")

	if t.Security.WalletLocation != "" || t.Security.SslServerDnMatch != "" ||
		t.Security.SslServerCertDn != "" || t.Security.SslAllowWeakDnMatch != "" {
		resC.WriteString("(security=")
		if t.Security.WalletLocation != "" {
			resC.WriteString(fmt.Sprintf("(wallet_location=%s)", t.Security.WalletLocation))
		}
		if t.Security.SslServerDnMatch != "" {
			resC.WriteString(fmt.Sprintf("(ssl_server_dn_match=%s)", t.Security.SslServerDnMatch))
		}
		if t.Security.SslAllowWeakDnMatch != "" {
			resC.WriteString(fmt.Sprintf("(ssl_allow_weak_dn_match=%s)", t.Security.SslAllowWeakDnMatch))
		}
		if t.Security.SslServerCertDn != "" {
			resC.WriteString(fmt.Sprintf("(ssl_server_cert_dn=\"%s\")", t.Security.SslServerCertDn))
		}
		resC.WriteString(")")
	}

	resC.WriteString(")")

	if len(t.Credentials.LogonMode) > 0 {
		resC.WriteString(fmt.Sprintf("?oracle.go.Credentials.logonMode=%s", t.Credentials.LogonMode))
	}
	return resC.String()
}

func (t *TestConfig) GetConnectionStringWithMergedConfig(config *TestConfig) string {
	merged := t.Clone()
	merged.MergeWith(config)
	return merged.GetConnectionStringWithProperties(nil)
}

func (t *TestConfig) IsAutonomousDatabase() bool {
	if strings.Contains(t.Database.Host, "oraclecloud.com") && strings.Contains(t.Database.ServiceName, "adb.oraclecloud.com") {
		return true
	}
	return false
}

// TestingEnvironment holds all parsed test configurations.
type TestingEnvironment struct {
	driverConfigs []TestConfig
}

// DefaultTestConfig is kept for compatibility with existing tests.
var DefaultTestConfig *TestConfig

func NewTestingEnvironment(fileName string) (TestingEnvironment, error) {
	var driverConfigs []TestConfig

	_, err := os.Stat(fileName)
	if os.IsNotExist(err) {
		return TestingEnvironment{}, fmt.Errorf("specified configuration file %s does not exist", fileName)
	}

	f, err := os.Open(fileName)
	if err != nil {
		return TestingEnvironment{}, fmt.Errorf("unable to open configuration %s: %v", fileName, err)
	}
	defer func() {
		_ = f.Close()
	}()

	decoder := json.NewDecoder(f)
	if err := decoder.Decode(&driverConfigs); err != nil {
		return TestingEnvironment{}, fmt.Errorf("unable to read configuration %s: %w", fileName, err)
	}
	for _, config := range driverConfigs {
		if config.Stress != nil && config.Stress.ResourceRetention != nil {
			if err := config.Stress.ResourceRetention.Validate(); err != nil {
				return TestingEnvironment{}, fmt.Errorf("configuration %q stress.resource_retention: %w", config.ConfigName, err)
			}
		}
		if config.Stress != nil && config.Stress.ConnectionLifecycle != nil {
			if err := config.Stress.ConnectionLifecycle.Validate(); err != nil {
				return TestingEnvironment{}, fmt.Errorf("configuration %q stress.connection_lifecycle: %w", config.ConfigName, err)
			}
		}
	}

	return TestingEnvironment{driverConfigs: driverConfigs}, nil
}

// GetConfig retrieve config by name
// Returns: the config if found and enabled
// Error: config is not found or disabled
func (e *TestingEnvironment) GetConfig(name string) (*TestConfig, error) {
	if e.driverConfigs == nil {
		return nil, fmt.Errorf("attempted to get a configuration, but no configurations are available")
	}
	for _, config := range e.driverConfigs {
		if config.ConfigName == name {
			if !config.Enabled {
				return nil, fmt.Errorf("configuration %s is disabled", name)
			}
			return &config, nil
		}
	}
	return nil, fmt.Errorf("no configuration %s found", name)
}

var TestEnvironement TestingEnvironment
var TestingConfig *TestConfig
