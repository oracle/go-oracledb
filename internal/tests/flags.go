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
	"flag"
	"fmt"
	"strings"
)

// Test configuration flag. This flag gives configuration file path
//
//	is mandatory to run the test
var ConfigFileName string

// Test configuration flag. This flag will specify which
// configuration to use.
var ConfigName string

type TestCategoryList []string

func (s *TestCategoryList) String() string {
	return fmt.Sprint(*s)
}

func (s *TestCategoryList) Set(value string) error {
	for _, cat := range strings.Split(value, ",") {
		*s = append(*s, cat)
	}
	return nil
}

// TestCategories category of tests to be un
var TestCategories TestCategoryList

func init() {

	flag.StringVar(&ConfigFileName, "driver.config.filename", "", "tests config name")
	flag.StringVar(&ConfigName, "driver.config.name", "", "tests config name")
	flag.Var(&TestCategories, "test.category", "tests category to be enabled, can be unitary,functional,robustness,... May be specified multiple times")
}

// InitConfig init the environment configuration
// Main task is to parse dirver config flags and populate the
// default configuration
func InitConfig() error {
	if !flag.Parsed() {
		flag.Parse()
	}
	if len(ConfigFileName) != 0 {
		env, err := NewTestingEnvironment(ConfigFileName)
		if err != nil {
			return fmt.Errorf("cannot get test environment : %w", err)
		}
		TestEnvironement = env

		if len(ConfigName) != 0 {
			TestingConfig, _ = TestEnvironement.GetConfig(ConfigName)
			// Keep DefaultTestConfig in sync for legacy driver API
			DefaultTestConfig = TestingConfig
		}
	}
	return nil
}
