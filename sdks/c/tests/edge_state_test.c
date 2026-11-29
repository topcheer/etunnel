/* et_edge_state() / et_edge_state_str() unit test (edge liveness probe,
 * PROTOCOL.md 3a). etunnel.c is compiled with its main() renamed, then linked
 * with this file (built by tests/edge_probe.sh):
 *
 *   cc -Dmain=etunnel_cli_main -c $(pkg-config --cflags libwebsockets libcurl json-c openssl) etunnel.c
 *   cc tests/edge_state_test.c etunnel.o -o /tmp/et-edge-state $(pkg-config --libs ...)
 *
 * Without a tunnel up the state is unknown; the live transitions are asserted
 * from the probe's log lines in edge_probe.sh.
 */
#include <stdio.h>
#include <string.h>

typedef enum et_edge_state {
    ET_EDGE_UNKNOWN = 0,
    ET_EDGE_OK = 1,
    ET_EDGE_UNREACHABLE = 2
} et_edge_state_t;

et_edge_state_t et_edge_state(void);
const char *et_edge_state_str(et_edge_state_t s);

int main(void) {
    int fails = 0;
    struct { et_edge_state_t s; const char *want; } cases[] = {
        { ET_EDGE_UNKNOWN, "unknown" },
        { ET_EDGE_OK, "ok" },
        { ET_EDGE_UNREACHABLE, "unreachable" },
    };
    for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        const char *got = et_edge_state_str(cases[i].s);
        if (strcmp(got, cases[i].want) != 0) {
            printf("FAIL: et_edge_state_str(%d) = %s, want %s\n", (int) cases[i].s, got, cases[i].want);
            fails++;
        }
    }
    if (et_edge_state() != ET_EDGE_UNKNOWN) {
        printf("FAIL: et_edge_state() before any probe = %s, want unknown\n", et_edge_state_str(et_edge_state()));
        fails++;
    }
    if (fails == 0) printf("PASS: c_edge_state getter + strings (unknown|ok|unreachable)\n");
    return fails == 0 ? 0 : 1;
}
