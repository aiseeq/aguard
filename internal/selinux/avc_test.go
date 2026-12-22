package selinux

import "testing"

const unconfined = "unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023"

// Строки — из журнала ноута 10–22.12.2026.
func TestParseRealDenials(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    Denial
	}{
		{`AVC avc:  denied  { write } for  pid=814912 comm="k.test" name="task" dev="proc" ino=8318841 scontext=unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023 tcontext=system_u:system_r:init_t:s0 tclass=dir permissive=0`,
			Denial{PID: 814912, Comm: "k.test", Action: "write", Target: "task", Dev: "proc", Class: "dir", SContext: unconfined, TContext: "system_u:system_r:init_t:s0"}},
		{`AVC avc:  denied  { map } for  pid=4161202 comm="rg" path="/proc/4161202/cgroup" dev="proc" ino=2644454589 scontext=unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023 tcontext=unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023 tclass=file permissive=0`,
			Denial{PID: 4161202, Comm: "rg", Action: "map", Target: "/proc/4161202/cgroup", Dev: "proc", Class: "file", SContext: unconfined, TContext: unconfined}},
		{`AVC avc:  denied  { watch } for  pid=3223911 comm="wfor" path="pipe:[903945380]" dev="pipefs" ino=903945380 scontext=unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023 tcontext=unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023 tclass=fifo_file permissive=0`,
			Denial{PID: 3223911, Comm: "wfor", Action: "watch", Target: "pipe:[903945380]", Dev: "pipefs", Class: "fifo_file", SContext: unconfined, TContext: unconfined}},
		// Имя с пробелом и кириллицей аудит пишет в hex без кавычек.
		{`AVC avc:  denied  { read open } for  pid=7 comm=6D7920D0BF name=D184 dev="dm-0" scontext=a tcontext=b tclass=file permissive=0`,
			Denial{PID: 7, Comm: "my п", Action: "read open", Target: "ф", Dev: "dm-0", Class: "file", SContext: "a", TContext: "b"}},
		{`AVC avc:  denied  { name_connect } for  pid=8 comm="nc" dest=8443 scontext=a tcontext=b tclass=tcp_socket permissive=0`,
			Denial{PID: 8, Comm: "nc", Action: "name_connect", Target: "dest=8443", Class: "tcp_socket", SContext: "a", TContext: "b"}},
	} {
		got, ok, err := Parse(tc.message)
		if err != nil || !ok || got != tc.want {
			t.Errorf("Parse(%s)\n got %+v %t\nwant %+v", tc.message, got, ok, tc.want)
		}
	}
	for _, message := range []string{
		"", "SYSCALL arch=c000003e syscall=257 success=no", `AVC avc:  granted  { load_policy } for  pid=1 comm="x"`,
		`AVC avc:  denied  { read } for  comm="x" tclass=file`, `AVC avc:  denied  { read } for  pid=0 comm="x"`,
	} {
		if d, ok, err := Parse(message); ok || err != nil {
			t.Errorf("Parse(%q) принял не отказ: %+v %v", message, d, err)
		}
	}
	if _, ok, err := Parse(`AVC avc:  denied  { read } for  pid=x1 comm="x"`); ok || err == nil {
		t.Errorf("испорченный pid: ok %t, ошибка %v", ok, err)
	}
}
