package connect

import (
	"reflect"
	"testing"
)

// Settings that were removed together with the code they selected. A field that
// comes back with a merge of an older branch would compile, be set, and do
// nothing, so each one is checked by name.
func TestRemovedSettingsStayRemoved(t *testing.T) {
	for _, removed := range []struct {
		settings any
		names    []string
	}{
		// nothing read these
		{settings: RemoteUserNatProviderSettings{}, names: []string{"IngressDispatchTimeout"}},
		{settings: WebRtcSettings{}, names: []string{"FastPathNoProgressTimeout"}},
	} {
		settingsType := reflect.TypeOf(removed.settings)
		for _, name := range removed.names {
			if _, ok := settingsType.FieldByName(name); ok {
				t.Errorf("%s.%s is back; nothing reads it", settingsType.Name(), name)
			}
		}
	}
}
