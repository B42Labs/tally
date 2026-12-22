package adapters

import "testing"

// TestIsBareMetal pins which flavors are bare-metal ones: those that ask for no
// vCPU and for at least one unit of a custom resource class. Either half alone
// describes a virtual machine.
func TestIsBareMetal(t *testing.T) {
	for name, tc := range map[string]struct {
		extraSpecs map[string]string
		want       bool
	}{
		"the four properties of the ironic guide": {
			extraSpecs: map[string]string{
				"resources:CUSTOM_BAREMETAL_GPU": "1", "resources:VCPU": "0", "resources:MEMORY_MB": "0",
				"resources:DISK_GB": "0",
			},
			want: true,
		},
		"a valid custom class beside one of zero": {
			extraSpecs: map[string]string{
				"resources:CUSTOM_A": "0", "resources:CUSTOM_B": "2", "resources:VCPU": "0",
			},
			want: true,
		},
		"a nil map":                   {extraSpecs: nil},
		"an empty map":                {extraSpecs: map[string]string{}},
		"no vCPU and no custom class": {extraSpecs: map[string]string{"resources:VCPU": "0"}},
		"a custom class without a vCPU count": {
			extraSpecs: map[string]string{"resources:CUSTOM_GPU": "1"},
		},
		"a custom class beside a vCPU": {
			extraSpecs: map[string]string{"resources:CUSTOM_GPU": "1", "resources:VCPU": "1"},
		},
		"a custom class of zero": {
			extraSpecs: map[string]string{"resources:CUSTOM_GPU": "0", "resources:VCPU": "0"},
		},
		"a negative custom class": {
			extraSpecs: map[string]string{"resources:CUSTOM_GPU": "-1", "resources:VCPU": "0"},
		},
		"a custom class that is no number": {
			extraSpecs: map[string]string{"resources:CUSTOM_GPU": "one", "resources:VCPU": "0"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := isBareMetal(tc.extraSpecs); got != tc.want {
				t.Errorf("isBareMetal(%v) = %t, want %t", tc.extraSpecs, got, tc.want)
			}
		})
	}
}

// TestParseConfigReadsIncludeRGW pins that the buckets are off unless a cloud
// asks for them. TestOpenStackRefusesAnUnusableConfig holds the refusals.
func TestParseConfigReadsIncludeRGW(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  map[string]any
		want bool
	}{
		"absent": {cfg: map[string]any{"os_cloud": "test"}},
		"false":  {cfg: map[string]any{"os_cloud": "test", "include_rgw": false}},
		"true":   {cfg: map[string]any{"os_cloud": "test", "include_rgw": true}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			parsed, err := parseConfig(tc.cfg)
			if err != nil {
				t.Fatalf("parseConfig() error = %v, want nil", err)
			}
			if parsed.includeRGW != tc.want {
				t.Errorf("includeRGW = %t, want %t", parsed.includeRGW, tc.want)
			}
		})
	}
}

// TestParseConfigReadsIncludeBaremetal pins that the detection is off unless a
// cloud asks for it. TestOpenStackRefusesAnUnusableConfig holds the refusals.
func TestParseConfigReadsIncludeBaremetal(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  map[string]any
		want bool
	}{
		"absent": {cfg: map[string]any{"os_cloud": "test"}},
		"false":  {cfg: map[string]any{"os_cloud": "test", "include_baremetal": false}},
		"true":   {cfg: map[string]any{"os_cloud": "test", "include_baremetal": true}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			parsed, err := parseConfig(tc.cfg)
			if err != nil {
				t.Fatalf("parseConfig() error = %v, want nil", err)
			}
			if parsed.includeBaremetal != tc.want {
				t.Errorf("includeBaremetal = %t, want %t", parsed.includeBaremetal, tc.want)
			}
		})
	}
}
