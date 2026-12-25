package connect

import (
	"slices"
	"testing"
)

// The order of a question's next try, over the default servers of both ip
// families: the operators that have not failed it, then the failed operators'
// other addresses, then the failed servers, the one that failed first ahead.
func TestDohFailedServersAreAskedLast(t *testing.T) {
	resolver := DefaultDnsResolverSettings()
	dohUrls := slices.Concat(resolver.RemoteDohUrlsIpv4, resolver.RemoteDohUrlsIpv6)
	failedServers := &dohFailedServers{}
	if ordered := failedServers.orderLast(dohUrls, dohUrlOperator); !slices.Equal(ordered, dohUrls) {
		t.Fatalf("with no failed server: %v, want the order as it was", ordered)
	}
	first, second := dohUrls[3], dohUrls[0]
	failedServers.add(second)
	failedServers.add(first)
	failedServers.add(second)

	want := []string{}
	for _, failedOperator := range []bool{false, true} {
		for _, dohUrl := range dohUrls {
			operator := dohUrlOperator(dohUrl)
			if dohUrl != first && dohUrl != second &&
				failedOperator == (operator == dohUrlOperator(first) || operator == dohUrlOperator(second)) {
				want = append(want, dohUrl)
			}
		}
	}
	want = append(want, first, second)
	if dohUrlOperator(want[0]) != dohUrlOperator(dohUrls[1]) || dohUrlOperator(want[2]) == dohUrlOperator(dohUrls[1]) {
		t.Fatalf("the default servers no longer fit this test: %v", want)
	}
	if ordered := failedServers.orderLast(dohUrls, dohUrlOperator); !slices.Equal(ordered, want) {
		t.Errorf("order %v, want %v", ordered, want)
	}
	var none *dohFailedServers
	none.add(first)
	if ordered := none.orderLast(dohUrls, dohUrlOperator); !slices.Equal(ordered, dohUrls) {
		t.Errorf("a lookup that keeps no failed servers: %v, want the order as it was", ordered)
	}
}
