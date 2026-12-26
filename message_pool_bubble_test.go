// A test that is the first of its process starts whatever starts once, inside
// its synctest bubble if it runs in one, where it would never end.
package connect

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
)

// The first use of the pools by a test in its bubble.
func TestMessagePoolFirstUseInABubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		MessagePoolReturn(MessagePoolGet(1))
	})
}

// The pools' statistics worker lives as long as the process: a bubble that
// started it could not end.
func TestMessagePoolFirstUseColdPoolLifecycle(t *testing.T) {
	testNativeBatchColdPoolLifecycle(t, "TestMessagePoolFirstUseInABubble")
}

// Each test of the contract expiration family passes as the only one of its
// process, so none of them leans on what an earlier test started, and the
// client each of them builds and cancels leaves nothing running.
func TestEachContractExpirationTestColdPoolLifecycle(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	output, err := exec.CommandContext(t.Context(), executable, "-test.list=^TestContractExpiration").Output()
	if err != nil {
		t.Fatal(err)
	}
	testNames := strings.Fields(string(output))
	if len(testNames) == 0 {
		t.Fatal("the family has no test")
	}
	for _, testName := range testNames {
		t.Logf("alone: %s", testName)
		testNativeBatchColdPoolLifecycle(t, testName)
	}
}
