package galera

import "testing"

func TestDetectMethodFromLog(t *testing.T) {
	cases := []struct {
		name string
		log  string
		want string
	}{
		{"clean IST", "WSREP: Receiving IST: 1200 writesets\nWSREP: IST received: uuid:5000", "IST"},
		{"clean SST", "WSREP: State transfer required\nWSREP: Initiating SST/IST transfer\nWSREP: Running: 'wsrep_sst_mariabackup ...'", "SST"},
		{
			// IST is attempted (markers logged early) but the donor cannot serve
			// the position, so it falls back to a full SST. Must report SST.
			name: "IST attempt then SST fallback",
			log: "WSREP: State transfer required\n" +
				"WSREP: Prepared IST receiver for 4000-4200\n" +
				"WSREP: IST receiver failed: requested seqno not in gcache\n" +
				"WSREP: Initiating SST/IST transfer\n" +
				"WSREP: Running: 'wsrep_sst_mariabackup ...'",
			want: "SST",
		},
		{
			name: "explicit IST not possible",
			log:  "WSREP: Prepared IST receiver\nWSREP: IST is not possible, falling back to SST",
			want: "SST",
		},
		{"nothing decisive", "WSREP: State transfer required\nWSREP: some other line", "unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, _ := detectMethodFromLog(c.log); got != c.want {
				t.Errorf("detectMethodFromLog() = %q, want %q", got, c.want)
			}
		})
	}
}
