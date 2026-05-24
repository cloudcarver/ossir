package app

import "testing"

func TestNormalizeOSSEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		endpoint string
		bucket   string
		want     string
	}{
		{
			name:     "service endpoint",
			endpoint: "https://oss-cn-shenzhen-internal.aliyuncs.com",
			bucket:   "brazosd-ossir",
			want:     "https://oss-cn-shenzhen-internal.aliyuncs.com",
		},
		{
			name:     "bucket endpoint",
			endpoint: "https://brazosd-ossir.oss-cn-shenzhen-internal.aliyuncs.com",
			bucket:   "brazosd-ossir",
			want:     "https://oss-cn-shenzhen-internal.aliyuncs.com",
		},
		{
			name:     "bucket endpoint without scheme",
			endpoint: "brazosd-ossir.oss-cn-shenzhen-internal.aliyuncs.com",
			bucket:   "brazosd-ossir",
			want:     "https://oss-cn-shenzhen-internal.aliyuncs.com",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := normalizeOSSEndpoint(tt.endpoint, tt.bucket); got != tt.want {
				t.Fatalf("normalizeOSSEndpoint() = %s, want %s", got, tt.want)
			}
		})
	}
}
