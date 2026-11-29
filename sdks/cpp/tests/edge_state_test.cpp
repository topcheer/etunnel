// et_edge_state() / et_edge_state_str() unit test (edge liveness probe,
// PROTOCOL.md 3a). etunnel.cpp is compiled with its main() renamed, then
// linked with this file (built by tests/edge_probe.sh):
//
//   g++ -std=c++17 -Dmain=etunnel_cli_main -c etunnel.cpp -o etunnel-lib.o
//   g++ -std=c++17 tests/edge_state_test.cpp etunnel-lib.o -o et-edge-state -lcurl
//
// Without a tunnel up the state is unknown; the live transitions are asserted
// from the probe's log lines in edge_probe.sh.
#include <cstdio>
#include <cstring>

enum class EdgeState { Unknown, Ok, Unreachable };
EdgeState et_edge_state();
const char *et_edge_state_str(EdgeState s);

int main() {
    int fails = 0;
    struct { EdgeState s; const char *want; } cases[] = {
        {EdgeState::Unknown, "unknown"},
        {EdgeState::Ok, "ok"},
        {EdgeState::Unreachable, "unreachable"},
    };
    for (const auto &c : cases) {
        const char *got = et_edge_state_str(c.s);
        if (std::strcmp(got, c.want) != 0) {
            std::printf("FAIL: et_edge_state_str(%d) = %s, want %s\n", (int) c.s, got, c.want);
            fails++;
        }
    }
    if (et_edge_state() != EdgeState::Unknown) {
        std::printf("FAIL: et_edge_state() before any probe = %s, want unknown\n", et_edge_state_str(et_edge_state()));
        fails++;
    }
    if (fails == 0) std::printf("PASS: cpp_edge_state getter + strings (unknown|ok|unreachable)\n");
    return fails == 0 ? 0 : 1;
}
