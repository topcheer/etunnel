/*
 * etunnel SDK for C (dependencies: libwebsockets >= 4, libcurl, json-c).
 * Buffer-based protocol client (bodies buffered per stream; no WS upgrades).
 *
 * Build:
 *   apt install libwebsockets-dev libcurl4-openssl-dev libjson-c-dev
 *   gcc etunnel.c -o etunnel -lwebsockets -lcurl -ljson-c
 * Run:
 *   ETUNNEL_SERVER=wss://t.etun.uk/tunnel ./etunnel 3000
 * Env: ETUNNEL_SERVER, ETUNNEL_LOCAL, ETUNNEL_TOKEN, ETUNNEL_SUBDOMAIN;
 *      ETUNNEL_RECONNECT=0 disables the reconnect supervisor;
 *      ETUNNEL_EDGE_PROBE_URL / ETUNNEL_EDGE_PROBE_INTERVAL configure the
 *      edge liveness probe (PROTOCOL.md 3a): the probe GETs the tunnel's own
 *      URL + /.well-known/etunnel-health; et_edge_state() exposes the result.
 */
#include <libwebsockets.h>
#include <curl/curl.h>
#include <json-c/json.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>
#include <stdatomic.h>
#include <pthread.h>
#include <signal.h>
#include <ctype.h>
#include <time.h>
#include <unistd.h>
#include <fcntl.h>
#include <sys/types.h>

#define MAXP 32768

/* Themed 502 page shown when the local app is down (same HTML as the other SDKs). */
static const char ERR_PAGE_A[] =
    "<!doctype html><html><head><meta charset=\"utf-8\">\n"
    "<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n"
    "<title>502 - local app down</title>\n"
    "<style>\n"
    ":root{--bg:#0b0e14;--panel:#0d1117;--line:#21262d;--fg:#e6edf3;--dim:#8b949e;--green:#3fb950}\n"
    "*{box-sizing:border-box;margin:0;padding:0}\n"
    "body{font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace;background:var(--bg);color:var(--fg);\n"
    "display:flex;min-height:100vh;align-items:center;justify-content:center;line-height:1.6}\n"
    "main{max-width:600px;padding:2.5rem 1.5rem;width:100%}\n"
    ".badge{display:inline-block;border:1px solid rgba(248,81,73,.4);color:#f85149;border-radius:99px;\n"
    "padding:.2rem .8rem;font-size:.72rem;letter-spacing:.08em;text-transform:uppercase;margin-bottom:1.1rem}\n"
    "h1{font-size:1.6rem;letter-spacing:-.01em;margin-bottom:.4rem}\n"
    "h1 .g{color:var(--green)}\n"
    "p{color:var(--dim);font-size:.9rem;margin-bottom:1.4rem}\n"
    ".panel{background:var(--panel);border:1px solid var(--line);border-radius:12px;padding:1.1rem 1.3rem;margin-bottom:1.1rem}\n"
    ".panel .k{color:var(--dim);font-size:.72rem;text-transform:uppercase;letter-spacing:.08em;margin-bottom:.3rem}\n"
    ".panel .v{font-size:.9rem;word-break:break-all}\n"
    ".err{color:#f85149}\n"
    ".tip{border-left:3px solid var(--green);padding:.8rem 1rem;margin-top:1.2rem;font-size:.82rem;color:var(--dim)}\n"
    ".tip b{color:var(--fg)}\n"
    "footer{margin-top:2rem;font-size:.75rem;color:var(--dim)}\n"
    "footer a{color:#58a6ff;text-decoration:none}\n"
    ".pulse{display:inline-block;width:.55em;height:.55em;border-radius:50%;background:var(--green);\n"
    "margin-right:.5em;animation:p 1.2s ease-in-out infinite}\n"
    "@keyframes p{0%,100%{opacity:1}50%{opacity:.25}}\n"
    "@media(prefers-reduced-motion:reduce){.pulse{animation:none}}\n"
    "</style></head><body><main>\n"
    "<span class=\"badge\">502 local app down</span>\n"
    "<h1>tunnel up, <span class=\"g\">local app</span> is not</h1>\n"
    "<p>The tunnel connection is alive, but nothing answered when we knocked.</p>\n"
    "<div class=\"panel\">\n"
    "<div class=\"k\">error</div><div class=\"v err\">";

static const char ERR_PAGE_B[] =
    "</div>\n"
    "</div>\n"
    "<div class=\"tip\"><span class=\"pulse\"></span><b>Fix:</b> start your local service and reload -\n"
    "the tunnel stays connected and keeps retrying for you.</div>\n"
    "<footer>powered by <a href=\"https://etun.uk\">etunnel</a></footer>\n"
    "</main></body></html>";

static char g_resume[512]; /* server-signed token: reclaim the subdomain on reconnect */
static int g_local_port = 3000;
static volatile sig_atomic_t g_stop = 0;

/* edge liveness probe settings (PROTOCOL.md 3a): ETUNNEL_EDGE_PROBE_URL
 * overrides the probe base URL ("" = the tunnel's public URL),
 * ETUNNEL_EDGE_PROBE_INTERVAL is seconds (0 = 60s default, negative =
 * disabled). The probe thread itself is per connection, see below. */
static char g_edge_base[512];
static long g_edge_interval_ms = 60000;
static int g_edge_probe_enabled = 1;

/* SDK version reported in hello.version. Stamped from VERSION by
 * scripts/bump-release.py (MANIFESTS entry below); -DETUNNEL_VERSION=..
 * overrides it for out-of-tree builds. */
#ifndef ETUNNEL_VERSION
#define ETUNNEL_VERSION "1.7.58"
#endif

/* ---- multi-target local routing (PROTOCOL.md §2) ------------------------- */
/* ETUNNEL_ROUTES="PREFIX=ADDR[,strip];..." (same shape as the Go CLI -route
 * flag, e.g. "/api=127.0.0.1:8080,strip;/=3000"). Longest prefix wins;
 * matching on segment boundaries; no match = local 404. */
#define MAX_ROUTES 32
typedef struct { char prefix[256]; char addr[128]; int strip; } route_t;
static route_t g_routes[MAX_ROUTES];
static int g_nroutes;

static void route_die(int i, const char *what) {
    fprintf(stderr, "etunnel: route[%d]: %s\n", i, what);
    exit(1);
}

static void parse_routes(const char *env) {
    if (!env) return;
    char spec[2048];
    if (snprintf(spec, sizeof(spec), "%s", env) >= (int) sizeof(spec)) route_die(0, "spec too long");
    char *save = NULL;
    int i = 0;
    for (char *item = strtok_r(spec, ";", &save); item; item = strtok_r(NULL, ";", &save), i++) {
        if (i >= MAX_ROUTES) route_die(i, "too many routes");
        route_t r;
        memset(&r, 0, sizeof(r));
        char *eq = strchr(item, '=');
        if (!eq) route_die(i, "want PREFIX=ADDR[,strip]");
        *eq = 0;
        char *addr = eq + 1;
        size_t alen = strlen(addr);
        if (alen > 6 && !strcmp(addr + alen - 6, ",strip")) { r.strip = 1; addr[alen - 6] = 0; }
        if (!item[0]) route_die(i, "prefix is required (use \"/\" for the fallback route)");
        if (!addr[0]) route_die(i, "addr is required");
        if (item[0] != '/') route_die(i, "prefix must start with '/'");
        if (snprintf(r.prefix, sizeof(r.prefix), "%s", item) >= (int) sizeof(r.prefix)) route_die(i, "prefix too long");
        if (snprintf(r.addr, sizeof(r.addr), "%s", addr) >= (int) sizeof(r.addr)) route_die(i, "addr too long");
        size_t pl = strlen(r.prefix);
        while (pl > 1 && r.prefix[pl - 1] == '/') r.prefix[--pl] = 0;
        for (int k = 0; k < g_nroutes; k++)
            if (!strcmp(g_routes[k].prefix, r.prefix)) route_die(i, "duplicate prefix");
        g_routes[g_nroutes++] = r;
    }
    /* longest prefix first (insertion sort, stable for equal lengths) */
    for (int a2 = 1; a2 < g_nroutes; a2++) {
        route_t key = g_routes[a2];
        int b = a2 - 1;
        while (b >= 0 && strlen(g_routes[b].prefix) < strlen(key.prefix)) { g_routes[b + 1] = g_routes[b]; b--; }
        g_routes[b + 1] = key;
    }
}

/* 1 = hit (addr/path filled), 0 = no route matches. */
static int route_for(const char *pq, char *addr, size_t addr_sz, char *path, size_t path_sz) {
    const char *q = strchr(pq, '?');
    size_t plen = q ? (size_t) (q - pq) : strlen(pq);
    const char *query = q ? q : "";
    for (int i = 0; i < g_nroutes; i++) {
        route_t *r = &g_routes[i];
        size_t l = strlen(r->prefix);
        int match = (l == 1 && r->prefix[0] == '/')
                    || (plen == l && !strncmp(pq, r->prefix, l))
                    || (plen > l && !strncmp(pq, r->prefix, l) && pq[l] == '/');
        if (!match) continue;
        const char *seg = pq;
        size_t seglen = plen;
        if (r->strip && l > 1) {
            if (plen == l) { seg = "/"; seglen = 1; }
            else { seg = pq + l; seglen = plen - l; }
        }
        if (snprintf(path, path_sz, "%.*s%s", (int) seglen, seg, query) >= (int) path_sz) continue;
        snprintf(addr, addr_sz, "%s", r->addr);
        return 1;
    }
    return 0;
}

/* both defined below: queue-only sends, safe from serve threads */
static int send_text(const char *json);
static int send_frame(unsigned char kind, uint32_t sid,
                      const unsigned char *payload, size_t n);

static void send_404(uint32_t sid) {
    char head[160];
    snprintf(head, sizeof(head),
        "{\"type\":\"res\",\"streamId\":%u,\"status\":404,\"headers\":{\"Content-Type\":[\"text/plain; charset=utf-8\"]}}",
        (unsigned) sid);
    send_text(head);
    static const char body[] = "404 page not found (no route matches this path)\n";
    send_frame(0x01, sid, (const unsigned char *) body, sizeof(body) - 1);
    send_frame(0x02, sid, NULL, 0);
}

typedef struct {
    uint32_t sid;          /* owning stream id: detects slot collisions (#48) */
    char method[16];
    char path[2048];
    char fwd_host[256];    /* X-Forwarded-Host from the server: the local app's public host */
    json_object *headers;  /* request headers from the server (owned ref) */
    unsigned char *body;
    size_t body_len;
} stream_buf_t;

#define MAX_STREAMS 128
static stream_buf_t g_streams[MAX_STREAMS]; /* indexed by sid % MAX_STREAMS (sids are small+odd) */
static pthread_mutex_t g_streams_mtx = PTHREAD_MUTEX_INITIALIZER;

/* ---- outbound queue (#48) ---------------------------------------------------
 * lws_write may only be called from the service-loop thread, and a detached
 * serve thread must never touch the wsi: the connection can be closed and the
 * wsi freed by LWS_CALLBACK_CLIENT_CLOSED while curl is still running (up to
 * 120s). Every outbound message is therefore queued here and drained by
 * LWS_CALLBACK_CLIENT_WRITEABLE in the service loop. */

typedef struct out_msg {
    struct out_msg *next;
    unsigned char *buf; /* LWS_PRE-prefixed, heap: no 64KB stack frame */
    size_t len;
    int is_text;
} out_msg_t;

static out_msg_t *g_out_head;
static out_msg_t **g_out_tail = &g_out_head;
static size_t g_out_bytes;
static pthread_mutex_t g_out_mtx = PTHREAD_MUTEX_INITIALIZER;

/* If the connection stalls while local apps keep answering, the queue could
 * grow without bound; past this cap new messages are dropped (and the stream
 * they belong to dies on the next FIN-less reset) instead of eating memory. */
#define OUTQ_MAX_BYTES (64u * 1024 * 1024)

static int outq_push(const void *data, size_t len, int is_text) {
    if (len > OUTQ_MAX_BYTES) return -1;
    out_msg_t *m = calloc(1, sizeof(*m));
    if (!m) return -1;
    m->buf = malloc(LWS_PRE + len);
    if (!m->buf) { free(m); return -1; }
    memcpy(m->buf + LWS_PRE, data, len);
    m->len = len;
    m->is_text = is_text;
    pthread_mutex_lock(&g_out_mtx);
    if (g_out_bytes > OUTQ_MAX_BYTES) {
        pthread_mutex_unlock(&g_out_mtx);
        free(m->buf); free(m);
        return -1;
    }
    g_out_bytes += len;
    *g_out_tail = m;
    g_out_tail = &m->next;
    pthread_mutex_unlock(&g_out_mtx);
    return 0;
}

/* lws_write can only buffer a limited chunk (bounded by the protocol's
 * rx_buffer_size); one call per message truncates large frames - the peer
 * then waits forever for bytes we never sent. Fragment instead: first chunk
 * carries the opcode + NO_FIN, middles are CONTINUATION + NO_FIN, the last
 * chunk completes the message. */
static int lws_write_msg(struct lws *wsi, const unsigned char *p, size_t len, int is_text) {
    enum lws_write_protocol first = is_text ? LWS_WRITE_TEXT : LWS_WRITE_BINARY;
    size_t off = 0;
    while (off < len) {
        size_t chunk = len - off > MAXP ? MAXP : len - off;
        int last = (off + chunk == len);
        int wp;
        if (off == 0) wp = last ? (int) first : (int) first | LWS_WRITE_NO_FIN;
        else wp = last ? LWS_WRITE_CONTINUATION : LWS_WRITE_CONTINUATION | LWS_WRITE_NO_FIN;
        int n = lws_write(wsi, (unsigned char *) p + off, chunk, (enum lws_write_protocol) wp);
        if (n < 0) return -1;
        if (n == 0) return -1; /* lws_write made no progress: retrying would spin (#60 nit) */
        off += (size_t) n;
    }
    return 0;
}

static void outq_drop(void);

static void outq_drain(struct lws *wsi) {
    for (;;) {
        pthread_mutex_lock(&g_out_mtx);
        out_msg_t *m = g_out_head;
        if (m) {
            g_out_head = m->next;
            if (!g_out_head) g_out_tail = &g_out_head;
            g_out_bytes -= m->len;
        }
        pthread_mutex_unlock(&g_out_mtx);
        if (!m) return;
        int rc = lws_write_msg(wsi, m->buf + LWS_PRE, m->len, m->is_text);
        free(m->buf);
        free(m);
        if (rc < 0) {
            outq_drop();  /* connection is going down: drop the rest */
            return;
        }
    }
}

static void outq_drop(void) {
    pthread_mutex_lock(&g_out_mtx);
    out_msg_t *m = g_out_head;
    while (m) {
        out_msg_t *nx = m->next;
        g_out_bytes -= m->len;
        free(m->buf);
        free(m);
        m = nx;
    }
    g_out_head = NULL;
    g_out_tail = &g_out_head;
    pthread_mutex_unlock(&g_out_mtx);
}

/* 1 when nothing is queued. */
static int outq_empty(void) {
    pthread_mutex_lock(&g_out_mtx);
    int empty = g_out_head == NULL;
    pthread_mutex_unlock(&g_out_mtx);
    return empty;
}

/* ---- wire frames ------------------------------------------------------------
 * All sends enqueue for the service loop; none touch the wsi directly. */

static int send_text(const char *json) {
    return outq_push(json, strlen(json), 1);
}

static int send_frame(unsigned char kind, uint32_t sid,
                      const unsigned char *payload, size_t n) {
    unsigned char *f = malloc(9 + n);
    if (!f) return -1;
    f[0] = kind;
    f[1] = sid >> 24; f[2] = sid >> 16; f[3] = sid >> 8; f[4] = sid & 0xFF;
    f[5] = (n >> 24) & 0xFF; f[6] = (n >> 16) & 0xFF; f[7] = (n >> 8) & 0xFF; f[8] = n & 0xFF;
    if (n) memcpy(f + 9, payload, n);
    int rc = outq_push(f, 9 + n, 0);
    free(f);
    return rc;
}

/* ---- local HTTP via curl ------------------------------------------------------ */

typedef struct {
    char *data;
    size_t len;
} grow_t;

static size_t grow_cb(char *p, size_t s, size_t n, void *u) {
    grow_t *g = u;
    char *nd = realloc(g->data, g->len + s * n + 1);
    if (!nd) return 0; /* curl treats 0 as an error and aborts the transfer */
    g->data = nd;
    memcpy(g->data + g->len, p, s * n);
    g->len += s * n;
    g->data[g->len] = 0; /* NUL-terminate: the header parse below reads C strings */
    return s * n;
}

static size_t header_cb(char *p, size_t s, size_t n, void *u) {
    return grow_cb(p, s, n, u);
}

typedef struct {
    uint32_t sid;
    char method[16];
    char path[2048];
    char fwd_host[256];
    json_object *headers; /* owned; freed with the stream */
    unsigned char *body;
    size_t body_len;
    int local_port;
} serve_arg_t;

/* forwardable_request_header filters hop-by-hop headers and the Host pair the
 * serve thread sets itself. */
static int forwardable_request_header(const char *k) {
    static const char *hop[] = {
        "connection", "proxy-connection", "keep-alive", "proxy-authenticate",
        "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade",
        "content-length", "host", "x-forwarded-host", NULL,
    };
    for (int i = 0; hop[i]; i++) {
        if (!strcasecmp(k, hop[i])) return 0;
    }
    return 1;
}

/* add_request_headers replays every header the server sent onto the local
 * request. Values containing CR/LF are dropped: a header value must never be
 * able to inject a second header line. */
static void add_request_headers(struct curl_slist **list, json_object *headers) {
    if (!headers || !json_object_is_type(headers, json_type_object)) return;
    json_object_object_foreach(headers, k, varr) {
        if (!k || !forwardable_request_header(k)) continue;
        size_t n = json_object_is_type(varr, json_type_array)
            ? json_object_array_length(varr) : 1;
        for (size_t i = 0; i < n; i++) {
            json_object *vj = json_object_is_type(varr, json_type_array)
                ? json_object_array_get_idx(varr, i) : varr;
            const char *v = json_object_get_string(vj);
            if (!v || strchr(k, '\r') || strchr(k, '\n') || strchr(v, '\r') || strchr(v, '\n')) continue;
            size_t need = strlen(k) + strlen(v) + 3;
            char *line = malloc(need);
            if (!line) return;
            snprintf(line, need, "%s: %s", k, v);
            struct curl_slist *nl = curl_slist_append(*list, line);
            free(line);
            if (nl) *list = nl;
        }
    }
}

static void *serve_thread(void *arg) {
    serve_arg_t *a = arg;
    CURL *curl = curl_easy_init();
    grow_t hdr = {0}, body = {0};
    long status = 502;
    struct curl_slist *req_hdrs = NULL;

    char url[2300];
    if (g_nroutes > 0) {
        char raddr[160], rpath[2048];
        if (!route_for(a->path, raddr, sizeof(raddr), rpath, sizeof(rpath))) {
            /* no route matched: 404 at the SDK edge, nothing dialed */
            send_404(a->sid);
            curl_easy_cleanup(curl);
            if (a->headers) json_object_put(a->headers);
            free(hdr.data); free(body.data); free(a->body); free(a);
            return NULL;
        }
        snprintf(url, sizeof(url), "http://%s%s", raddr, rpath);
    } else {
        snprintf(url, sizeof(url), "http://127.0.0.1:%d%s", a->local_port, a->path);
    }
    curl_easy_setopt(curl, CURLOPT_URL, url);
    curl_easy_setopt(curl, CURLOPT_CUSTOMREQUEST, a->method);
    curl_easy_setopt(curl, CURLOPT_TIMEOUT, 120L);
    /* Host header parity with the Go SDK (sdk/stream.go): the local app sees
     * its public host (X-Forwarded-Host from the server) as Host, so absolute
     * URLs and Origin/Host same-origin checks work through the tunnel; the
     * X-Forwarded-Host header itself is forwarded too. libcurl replaces its
     * own Host with a custom "Host:" header. */
    if (a->fwd_host[0]) {
        char h[280];
        snprintf(h, sizeof(h), "Host: %s", a->fwd_host);
        struct curl_slist *nl = curl_slist_append(req_hdrs, h);
        if (nl) req_hdrs = nl;
        snprintf(h, sizeof(h), "X-Forwarded-Host: %s", a->fwd_host);
        nl = curl_slist_append(req_hdrs, h);
        if (nl) req_hdrs = nl;
    }
    /* Forward every other request header the server sent (Cookie,
     * Authorization, Content-Type, webhook signatures, ...). The previous
     * version only carried Host/X-Forwarded-Host, so authenticated and
     * signature-checked local apps never worked through the C SDK. */
    add_request_headers(&req_hdrs, a->headers);
    if (req_hdrs) curl_easy_setopt(curl, CURLOPT_HTTPHEADER, req_hdrs);
    curl_easy_setopt(curl, CURLOPT_HEADERFUNCTION, header_cb);
    curl_easy_setopt(curl, CURLOPT_HEADERDATA, &hdr);
    curl_easy_setopt(curl, CURLOPT_WRITEFUNCTION, grow_cb);
    curl_easy_setopt(curl, CURLOPT_WRITEDATA, &body);
    if (a->body_len && strcmp(a->method, "GET") != 0 && strcmp(a->method, "HEAD") != 0) {
        curl_easy_setopt(curl, CURLOPT_POSTFIELDS, a->body);
        curl_easy_setopt(curl, CURLOPT_POSTFIELDSIZE, (long) a->body_len);
    }
    CURLcode rc = curl_easy_perform(curl);
    if (rc == CURLE_OK) {
        curl_easy_getinfo(curl, CURLINFO_RESPONSE_CODE, &status);
    } else {
        /* local app down: themed 502 page (error text truncated to 256 bytes).
         * The partial body received before the failure is discarded, not
         * leaked (#48 LOW). */
        char emsg[257];
        snprintf(emsg, sizeof(emsg), "%s", curl_easy_strerror(rc));
        char esc[256 * 6 + 1];
        size_t el = 0;
        for (size_t k = 0; emsg[k]; k++) {
            if (emsg[k] == '&') { memcpy(esc + el, "&amp;", 5); el += 5; }
            else if (emsg[k] == '<') { memcpy(esc + el, "&lt;", 4); el += 4; }
            else if (emsg[k] == '>') { memcpy(esc + el, "&gt;", 4); el += 4; }
            else esc[el++] = emsg[k];
        }
        esc[el] = 0;
        char *page = malloc(strlen(ERR_PAGE_A) + el + strlen(ERR_PAGE_B) + 1);
        sprintf(page, "%s%s%s", ERR_PAGE_A, esc, ERR_PAGE_B);
        free(body.data);
        body.data = page;
        body.len = strlen(page);
        free(hdr.data);
        hdr.data = strdup("Content-Type: text/html; charset=utf-8\r\n");
    }
    curl_easy_cleanup(curl);
    curl_slist_free_all(req_hdrs);

    /* res json with headers from raw header block */
    json_object *hdrs = json_object_new_object();
    char *h = hdr.data ? hdr.data : "";
    char *save = NULL;
    for (char *line = strtok_r(h, "\r\n", &save); line; line = strtok_r(NULL, "\r\n", &save)) {
        char *colon = strchr(line, ':');
        if (!colon) continue;
        *colon = 0;
        char *v = colon + 1;
        while (*v == ' ') v++;
        for (char *c = line; *c; c++) *c = tolower(*c);
        if (!strcmp(line, "content-length") || !strcmp(line, "connection")
            || !strcmp(line, "transfer-encoding") || !strcmp(line, "keep-alive")) continue;
        /* Repeated headers (Set-Cookie) must keep every value: json-c objects
         * hold one member per name, so append to the existing array instead
         * of replacing it (which dropped all but the last cookie). */
        json_object *arr = json_object_object_get(hdrs, line);
        if (!arr) {
            arr = json_object_new_array();
            if (!arr) continue;
            json_object_object_add(hdrs, line, arr);
        }
        json_object_array_add(arr, json_object_new_string(v));
    }
    json_object *res = json_object_new_object();
    json_object_object_add(res, "type", json_object_new_string("res"));
    json_object_object_add(res, "streamId", json_object_new_int((int) a->sid));
    json_object_object_add(res, "status", json_object_new_int((int) status));
    json_object_object_add(res, "headers", hdrs);
    const char *j = json_object_to_json_string(res);
    /* Enqueue only: this thread must never touch the (possibly freed) wsi.
     * The service loop drains the queue; a huge header block used to be
     * memcpy'd into a 64KB stack buffer here (#48 HIGH). */
    send_text(j);
    json_object_put(res);

    size_t i = 0;
    while (i < body.len) {
        size_t n = body.len - i > MAXP ? MAXP : body.len - i;
        send_frame(0x01, a->sid, (const unsigned char *) body.data + i, n);
        i += n;
    }
    send_frame(0x02, a->sid, NULL, 0);

    if (a->headers) json_object_put(a->headers);
    free(hdr.data); free(body.data); free(a->body); free(a);
    return NULL;
}

/* ---- edge liveness probe (PROTOCOL.md 3a; Go sdk/edge.go parity) -------------
 * ping/pong only proves the control socket is alive - the public hostname
 * can stop routing while the socket stays up. The probe thread GETs the
 * tunnel's own URL + ET_EDGE_HEALTH_PATH on the host's default network path
 * (libcurl defaults, environment proxies honoured), classifies the answer
 * and makes it observable (et_edge_state()). Only the edge itself saying it
 * no longer knows the hostname closes the tunnel, so a reconnect re-lands it. */

#define ET_EDGE_HEALTH_PATH "/.well-known/etunnel-health"
#define ET_EDGE_HEADER "X-Etunnel-Edge"
#define ET_EDGE_LOST_REASON "edge lost tunnel"
#define ET_EDGE_LOST_THRESHOLD 2          /* consecutive "tunnel unknown" answers */
#define ET_EDGE_FAIL_LOG_EVERY_MS (5L * 60 * 1000)

static long long now_ms(void);

/* What the most recent edge probe established about the public hostname. */
typedef enum et_edge_state {
    ET_EDGE_UNKNOWN = 0,     /* no probe has completed yet (fresh tunnel / disabled) */
    ET_EDGE_OK = 1,          /* the edge answered for this tunnel's hostname */
    ET_EDGE_UNREACHABLE = 2  /* not reachable from this host; the tunnel stays up */
} et_edge_state_t;

static _Atomic int g_edge_state = ET_EDGE_UNKNOWN;
static char g_edge_hostname[256];
static pthread_t g_edge_th;
static int g_edge_th_started = 0;
static volatile sig_atomic_t g_edge_stop = 0;            /* set by the supervisor when the connection ends */
static volatile sig_atomic_t g_edge_close_after_flush = 0; /* probe asked for a close; drop after the bye is flushed */

/* et_edge_state returns the result of the most recent edge probe for the
 * current tunnel (ET_EDGE_UNKNOWN while no tunnel is up). */
et_edge_state_t et_edge_state(void) {
    return (et_edge_state_t) atomic_load(&g_edge_state);
}

/* et_edge_state_str renders an et_edge_state_t as "unknown"|"ok"|"unreachable". */
const char *et_edge_state_str(et_edge_state_t s) {
    switch (s) {
    case ET_EDGE_OK: return "ok";
    case ET_EDGE_UNREACHABLE: return "unreachable";
    default: return "unknown";
    }
}

typedef struct {
    long status;
    int marked;
    char err[256];
} edge_result;

typedef struct {
    char url[1024];      /* public URL from welcome */
    char hostname[256];  /* welcome.hostname: what the edge routes by */
    char base[512];      /* override base URL ("" = url) */
    long interval_ms;
} edge_probe_args;

static size_t edge_discard_cb(char *p, size_t s, size_t n, void *u) {
    (void) p; (void) u;
    return s * n;
}

typedef struct { int marked; } edge_hdr_ctx;

static size_t edge_header_cb(char *p, size_t s, size_t n, void *u) {
    edge_hdr_ctx *c = u;
    size_t len = s * n;
    if (len > sizeof(ET_EDGE_HEADER) && !strncasecmp(p, ET_EDGE_HEADER ":", sizeof(ET_EDGE_HEADER))) c->marked = 1;
    return len;
}

/* Non-zero aborts the transfer: a probe in flight when the tunnel closes
 * must not hold up the supervisor's pthread_join for the whole timeout. */
static int edge_progress_cb(void *clientp, curl_off_t dltotal, curl_off_t dlnow,
                            curl_off_t ultotal, curl_off_t ulnow) {
    (void) clientp; (void) dltotal; (void) dlnow; (void) ultotal; (void) ulnow;
    return g_edge_stop ? 1 : 0;
}

/* One probe. Returns 0 when an HTTP answer arrived (status/marked filled),
 * -1 on a transport error (err filled). */
static int edge_probe_once(const char *url, const char *host_override, edge_result *r) {
    CURL *c = curl_easy_init();
    if (!c) { snprintf(r->err, sizeof(r->err), "curl init failed"); return -1; }
    struct curl_slist *hdrs = NULL;
    char buf[320];
    hdrs = curl_slist_append(hdrs, "Accept: application/json");
    hdrs = curl_slist_append(hdrs, "Cache-Control: no-store");
    snprintf(buf, sizeof(buf), "User-Agent: etunnel-edge-probe/%s", ETUNNEL_VERSION);
    hdrs = curl_slist_append(hdrs, buf);
    if (host_override && *host_override) {
        /* Dial the override, but ask for the tunnel's own hostname: the edge
         * routes (and vouches) by Host, not by IP. */
        snprintf(buf, sizeof(buf), "Host: %s", host_override);
        hdrs = curl_slist_append(hdrs, buf);
    }
    edge_hdr_ctx hc = {0};
    curl_easy_setopt(c, CURLOPT_URL, url);
    curl_easy_setopt(c, CURLOPT_HTTPGET, 1L);
    curl_easy_setopt(c, CURLOPT_FOLLOWLOCATION, 1L);
    curl_easy_setopt(c, CURLOPT_MAXREDIRS, 10L);
    curl_easy_setopt(c, CURLOPT_TIMEOUT, 10L);
    curl_easy_setopt(c, CURLOPT_NOPROGRESS, 0L);
    curl_easy_setopt(c, CURLOPT_XFERINFOFUNCTION, edge_progress_cb);
    curl_easy_setopt(c, CURLOPT_HTTPHEADER, hdrs);
    curl_easy_setopt(c, CURLOPT_WRITEFUNCTION, edge_discard_cb);
    curl_easy_setopt(c, CURLOPT_HEADERFUNCTION, edge_header_cb);
    curl_easy_setopt(c, CURLOPT_HEADERDATA, &hc);
    CURLcode rc = curl_easy_perform(c);
    long status = 0;
    curl_easy_getinfo(c, CURLINFO_RESPONSE_CODE, &status);
    curl_slist_free_all(hdrs);
    curl_easy_cleanup(c);
    r->status = status;
    r->marked = hc.marked;
    if (rc != CURLE_OK) {
        snprintf(r->err, sizeof(r->err), "%s", curl_easy_strerror(rc));
        return -1;
    }
    return 0;
}

/* Probe loop: first probe after min(interval, 3s), then every interval, until
 * the tunnel closes. Mirrors Go's edgeProbeLoop: marked 200 = ok; marked 404
 * counts towards the lost threshold (state untouched); anything else is
 * unreachable - logged on transition, then at most every 5 min - and the
 * tunnel is kept. */
static void *edge_probe_thread(void *arg) {
    edge_probe_args *a = arg;
    char target[1536];
    snprintf(target, sizeof(target), "%s%s", a->base[0] ? a->base : a->url, ET_EDGE_HEALTH_PATH);
    const char *host_override = a->base[0] ? a->hostname : NULL;
    long delay = a->interval_ms < 3000 ? a->interval_ms : 3000;
    int lost = 0;
    long long last_fail_log = 0;
    et_edge_state_t state = ET_EDGE_UNKNOWN;
    while (!g_edge_stop) {
        for (long slept = 0; slept < delay && !g_edge_stop; ) {  /* sliced: stop-responsive */
            struct timespec ts;
            long slice = delay - slept > 100 ? 100 : delay - slept;
            ts.tv_sec = slice / 1000;
            ts.tv_nsec = (slice % 1000) * 1000000L;
            nanosleep(&ts, NULL);
            slept += slice;
        }
        if (g_edge_stop) break;
        delay = a->interval_ms;

        et_edge_state_t st = ET_EDGE_UNREACHABLE;
        int tunnel_lost = 0;
        char err[400];
        edge_result r;
        memset(&r, 0, sizeof(r));
        if (edge_probe_once(target, host_override, &r) != 0) {
            snprintf(err, sizeof(err), "etunnel: edge probe: %s", r.err);
        } else if (!r.marked) {
            snprintf(err, sizeof(err), "etunnel: edge probe: %s answered %ld without %s (not an etunnel edge)",
                     a->hostname, r.status, ET_EDGE_HEADER);
        } else if (r.status == 200) {
            st = ET_EDGE_OK;
            err[0] = 0;
        } else if (r.status == 404) {
            st = ET_EDGE_UNKNOWN;
            tunnel_lost = 1;
            snprintf(err, sizeof(err), "etunnel: edge probe: %s: edge reports no tunnel for this hostname", a->hostname);
        } else {
            snprintf(err, sizeof(err), "etunnel: edge probe: %s: unexpected status %ld", a->hostname, r.status);
        }
        lost = tunnel_lost ? lost + 1 : 0;
        if (!tunnel_lost) {
            if (st != state) {
                state = st;
                atomic_store(&g_edge_state, (int) st);
                if (st == ET_EDGE_OK) {
                    fprintf(stderr, "etunnel: edge reachable: %s routes to this tunnel\n", a->hostname);
                } else if (st == ET_EDGE_UNREACHABLE) {
                    fprintf(stderr, "etunnel: edge unreachable: %s (the public URL may not work from this host; tunnel kept)\n", err);
                    last_fail_log = now_ms();
                }
            } else if (st == ET_EDGE_UNREACHABLE && now_ms() - last_fail_log >= ET_EDGE_FAIL_LOG_EVERY_MS) {
                fprintf(stderr, "etunnel: edge still unreachable: %s\n", err);
                last_fail_log = now_ms();
            }
        }
        if (lost >= ET_EDGE_LOST_THRESHOLD) {
            fprintf(stderr, "etunnel: edge does not know this tunnel (%d consecutive probes): closing so a reconnect re-lands it\n", lost);
            char bye[128];
            snprintf(bye, sizeof(bye), "{\"type\":\"bye\",\"reason\":\"%s\"}", ET_EDGE_LOST_REASON);
            send_text(bye);
            /* the service loop flushes the queue, then closes the socket
             * (LWS_CALLBACK_CLIENT_WRITEABLE below) */
            g_edge_close_after_flush = 1;
            break;
        }
    }
    free(a);
    return NULL;
}

/* welcome.hostname, or the URL's authority when the server omitted it. */
static void edge_set_hostname(const char *hostname, const char *url) {
    if (hostname && *hostname) {
        snprintf(g_edge_hostname, sizeof(g_edge_hostname), "%s", hostname);
        return;
    }
    const char *p = strstr(url, "://");
    p = p ? p + 3 : url;
    size_t n = strcspn(p, "/?#" );
    if (n >= sizeof(g_edge_hostname)) n = sizeof(g_edge_hostname) - 1;
    memcpy(g_edge_hostname, p, n);
    g_edge_hostname[n] = 0;
}

/* Starts the probe thread for the connection that just got its welcome. */
static void edge_probe_start(const char *url, const char *hostname) {
    g_edge_stop = 0;
    g_edge_close_after_flush = 0;
    atomic_store(&g_edge_state, (int) ET_EDGE_UNKNOWN);
    edge_set_hostname(hostname, url);
    if (!g_edge_probe_enabled || g_edge_th_started) return;
    edge_probe_args *a = calloc(1, sizeof(*a));
    if (!a) return;
    snprintf(a->url, sizeof(a->url), "%s", url);
    snprintf(a->hostname, sizeof(a->hostname), "%s", g_edge_hostname);
    snprintf(a->base, sizeof(a->base), "%s", g_edge_base);
    a->interval_ms = g_edge_interval_ms;
    if (pthread_create(&g_edge_th, NULL, edge_probe_thread, a) == 0) {
        g_edge_th_started = 1;
    } else {
        free(a);
    }
}

/* Joins the probe thread after the connection ended (no leaked threads). */
static void edge_probe_join(void) {
    g_edge_stop = 1;
    if (g_edge_th_started) {
        pthread_join(g_edge_th, NULL);
        g_edge_th_started = 0;
    }
}

/* ---- libwebsockets ------------------------------------------------------------ */

static int ws_cb(struct lws *wsi, enum lws_callback_reasons reason,
                 void *user, void *in, size_t len) {
    (void) user; /* lws owns the per-session pointer; this client keeps none */
    switch (reason) {
    case LWS_CALLBACK_CLIENT_ESTABLISHED: {
        const char *tok = getenv("ETUNNEL_TOKEN");
        const char *sub = getenv("ETUNNEL_SUBDOMAIN");
        /* Build hello with json-c: the previous hand-written format string
         * omitted the closing quote of the resume value, so every reconnect
         * that replayed a resume token sent invalid JSON (bad_message). */
        json_object *hello = json_object_new_object();
        json_object_object_add(hello, "type", json_object_new_string("hello"));
        json_object_object_add(hello, "proto", json_object_new_int(1));
        json_object_object_add(hello, "version", json_object_new_string(ETUNNEL_VERSION));
        if (sub && *sub) json_object_object_add(hello, "subdomain", json_object_new_string(sub));
        if (tok && *tok) json_object_object_add(hello, "token", json_object_new_string(tok));
        if (g_resume[0]) json_object_object_add(hello, "resume", json_object_new_string(g_resume));
        const char *policy = getenv("ETUNNEL_POLICY");
        if (policy && *policy) {
            json_object *pj = json_tokener_parse(policy);
            if (!pj || !json_object_is_type(pj, json_type_object)) {
                if (pj) json_object_put(pj);
                fprintf(stderr, "etunnel: ETUNNEL_POLICY must be a JSON object\n");
                exit(2);
            }
            json_object_object_add(hello, "policy", pj);
        }
        char client[96];
        snprintf(client, sizeof(client), "etunnel-c/%s", ETUNNEL_VERSION);
        json_object_object_add(hello, "client", json_object_new_string(client));
        send_text(json_object_to_json_string(hello));
        json_object_put(hello);
        break;
    }
    case LWS_CALLBACK_CLIENT_RECEIVE: {
        if (lws_frame_is_binary(wsi)) {
            unsigned char *b = in;
            if (len < 9) break;
            unsigned char kind = b[0];
            uint32_t sid = ((uint32_t) b[1] << 24) | ((uint32_t) b[2] << 16)
                         | ((uint32_t) b[3] << 8) | b[4];
            uint32_t n = ((uint32_t) b[5] << 24) | ((uint32_t) b[6] << 16)
                       | ((uint32_t) b[7] << 8) | b[8];
            pthread_mutex_lock(&g_streams_mtx);
            stream_buf_t *st = &g_streams[sid % MAX_STREAMS];
            if (st->method[0] && st->sid == sid) {  /* stale slot: not ours */
                if (kind == 0x01) {
                    size_t take = n < len - 9 ? n : len - 9;
                    unsigned char *nd = realloc(st->body, st->body_len + take);
                    if (!nd) {
                        pthread_mutex_unlock(&g_streams_mtx);
                        break;  /* stream is dead until the next FIN resets it */
                    }
                    st->body = nd;
                    memcpy(st->body + st->body_len, b + 9, take);
                    st->body_len += take;
                } else if (kind == 0x02) {
                    serve_arg_t *a = calloc(1, sizeof(*a));
                    if (!a) {
                        pthread_mutex_unlock(&g_streams_mtx);
                        break;
                    }
                    a->sid = sid;
                    memcpy(a->method, st->method, sizeof(a->method));
                    memcpy(a->path, st->path, sizeof(a->path));
                    a->body = st->body;
                    a->body_len = st->body_len;
                    a->local_port = g_local_port;
                    memcpy(a->fwd_host, st->fwd_host, sizeof(a->fwd_host));
                    a->headers = st->headers; /* ownership moves to the serve thread */
                    st->headers = NULL;
                    st->body = NULL; st->body_len = 0;
                    st->method[0] = 0;  /* slot free: the stream moved to serve */
                    pthread_t th;
                    if (pthread_create(&th, NULL, serve_thread, a) != 0) {
                        if (a->headers) json_object_put(a->headers);
                        free(a->body);
                        free(a);
                    } else {
                        pthread_detach(th);
                    }
                } else if (kind == 0x03) {
                    free(st->body); st->body = NULL; st->body_len = 0;
                    if (st->headers) { json_object_put(st->headers); st->headers = NULL; }
                    st->method[0] = 0;
                }
            }
            /* frames for a sid that lost its slot are dropped: with 128
             * slots and sids colliding, silent cross-stream overwrites were
             * the bug (#48 MED) */
            pthread_mutex_unlock(&g_streams_mtx);
        } else {
            char *t = strndup(in, len);
            json_object *m = json_tokener_parse(t);
            if (m) {
                const char *type = json_object_get_string(json_object_object_get(m, "type"));
                if (type && !strcmp(type, "welcome")) {
                    /* #338: PROTOCOL.md section 3 both-sides version gate -
                     * reject newer protocols loudly; missing proto = v1. */
                    json_object *jp = json_object_object_get(m, "proto");
                    if (jp && json_object_get_int(jp) > 1) {
                        fprintf(stderr, "etunnel: proto_version: server speaks protocol v%d; update the SDK\n",
                            json_object_get_int(jp));
                        exit(2);
                    }
                    const char *rt = json_object_get_string(json_object_object_get(m, "resumeToken"));
                    if (rt) snprintf(g_resume, sizeof(g_resume), "%s", rt);
                    const char *url = json_object_get_string(json_object_object_get(m, "url"));
                    edge_probe_start(url ? url : "", json_object_get_string(json_object_object_get(m, "hostname")));
                    printf("TUNNEL_URL: %s\n", url);
                    fflush(stdout);
                } else if (type && !strcmp(type, "req")) {
                    uint32_t sid = (uint32_t) json_object_get_int(json_object_object_get(m, "streamId"));
                    pthread_mutex_lock(&g_streams_mtx);
                    stream_buf_t *st = &g_streams[sid % MAX_STREAMS];
                    if (st->method[0] && st->sid != sid) {
                        /* slot still held by a colliding stream: the old one is
                         * stale by definition (the server moved on) - replace
                         * it instead of silently mixing two streams' data */
                        fprintf(stderr, "etunnel: stream slot collision: sid %u replaces %u\n",
                                sid, st->sid);
                        free(st->body); st->body = NULL; st->body_len = 0;
                        if (st->headers) { json_object_put(st->headers); st->headers = NULL; }
                    }
                    st->sid = sid;
                    snprintf(st->method, sizeof(st->method), "%s",
                        json_object_get_string(json_object_object_get(m, "method")) ?: "GET");
                    snprintf(st->path, sizeof(st->path), "%s",
                        json_object_get_string(json_object_object_get(m, "path")) ?: "/");
                    free(st->body); st->body = NULL; st->body_len = 0;
                    if (st->headers) { json_object_put(st->headers); st->headers = NULL; }
                    /* Keep every request header for serve_thread; the server's
                     * header map is owned by this ref so the message can be
                     * freed before the local request runs. */
                    json_object *hdrs = json_object_object_get(m, "headers");
                    if (hdrs && json_object_is_type(hdrs, json_type_object)) {
                        st->headers = json_object_get(hdrs);
                    }
                    /* X-Forwarded-Host (set by the server) = the local app's
                     * public host; serve_thread forwards it as Host. */
                    json_object *fh = hdrs ? json_object_object_get(hdrs, "X-Forwarded-Host") : NULL;
                    const char *fh_s = NULL;
                    if (fh && json_object_is_type(fh, json_type_array)) {
                        fh_s = json_object_get_string(json_object_array_get_idx(fh, 0));
                    } else if (fh) {
                        fh_s = json_object_get_string(fh);
                    }
                    snprintf(st->fwd_host, sizeof(st->fwd_host), "%s", (fh_s && *fh_s) ? fh_s : "");
                    pthread_mutex_unlock(&g_streams_mtx);
                } else if (type && !strcmp(type, "ping")) {
                    char pong[64];
                    snprintf(pong, sizeof(pong), "{\"type\":\"pong\",\"ts\":%lld}",
                        (long long) (json_object_get_int64(json_object_object_get(m, "ts"))));
                    send_text(pong);
                } else if (type && !strcmp(type, "bye")) {
                    g_stop = 1;
                } else if (type && !strcmp(type, "error")) {
                    /* Server error frame (protocol section 3). client_outdated and
                     * proto_version cannot be fixed by retrying: print the server's
                     * message verbatim and exit non-zero (the upgrade URL is in the
                     * message). Any other code is reported and the connection ends
                     * as before. */
                    const char *code = json_object_get_string(json_object_object_get(m, "code"));
                    const char *msg = json_object_get_string(json_object_object_get(m, "message"));
                    if (code && (!strcmp(code, "client_outdated") || !strcmp(code, "proto_version"))) {
                        fprintf(stderr, "etunnel: %s\n", msg ? msg : code);
                        exit(2);
                    }
                    fprintf(stderr, "etunnel: server error: %s%s%s\n",
                        code ? code : "", (code && msg) ? ": " : "", msg ? msg : "");
                    g_stop = 1;
                }
                json_object_put(m);
            }
            free(t);
        }
        break;
    }
    case LWS_CALLBACK_CLIENT_WRITEABLE:
        /* The only place lws_write is legal: drain the outbound queue that
         * hello/pong/serve threads fill (#48 HIGH). */
        outq_drain(wsi);
        /* The edge probe asked for a close (edge lost tunnel): once its bye
         * is on the wire, drop the connection - a non-zero return closes it. */
        if (g_edge_close_after_flush && outq_empty()) return -1;
        break;
    case LWS_CALLBACK_CLIENT_CONNECTION_ERROR:
        fprintf(stderr, "etunnel: connection error: %s\n", (char *) in);
        outq_drop();
        g_stop = 1;
        break;
    case LWS_CALLBACK_CLIENT_CLOSED:
        /* the wsi dies here: everything still queued belongs to a dead
         * connection */
        outq_drop();
        /* Partial streams do not survive a reconnect: release their buffered
         * bodies and header maps so a flapping supervisor cannot grow them
         * without bound. */
        pthread_mutex_lock(&g_streams_mtx);
        for (int i = 0; i < MAX_STREAMS; i++) {
            free(g_streams[i].body);
            g_streams[i].body = NULL;
            g_streams[i].body_len = 0;
            if (g_streams[i].headers) {
                json_object_put(g_streams[i].headers);
                g_streams[i].headers = NULL;
            }
            g_streams[i].method[0] = 0;
            g_streams[i].sid = 0;
        }
        pthread_mutex_unlock(&g_streams_mtx);
        if (g_edge_close_after_flush)
            fprintf(stderr, "etunnel: connection closed (%s)\n", ET_EDGE_LOST_REASON);
        g_stop = 1;
        break;
    default:
        break;
    }
    return 0;
}

static const struct lws_protocols protocols[] = {
    {"etunnel", ws_cb, 0, 128 * 1024, 0, NULL, 0},
    {NULL, NULL, 0, 0, 0, NULL, 0}
};

/* ---- CLI supervisor ----------------------------------------------------------- */

/* Set by SIGINT/SIGTERM only: the tunnel loop must not reconnect after it. */
static volatile sig_atomic_t g_stopped = 0;

static void on_sigint(int sig) { (void) sig; g_stopped = 1; g_stop = 1; }

static long long now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long long) ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

/* Drop per-stream buffers: stream ids are only meaningful on the connection
 * that handed them out, so nothing may survive a reconnect. */
static void reset_streams(void) {
    pthread_mutex_lock(&g_streams_mtx);
    for (int i = 0; i < MAX_STREAMS; i++) {
        free(g_streams[i].body);
        memset(&g_streams[i], 0, sizeof(g_streams[i]));
    }
    pthread_mutex_unlock(&g_streams_mtx);
}

int main(int argc, char **argv) {
    signal(SIGINT, on_sigint);
    signal(SIGTERM, on_sigint);
    /* #358: ETUNNEL_LOCAL accepts a port or host:port (contract). atoi on a
     * host:port form silently dialed port 0 - now parsed with validation and
     * a clean error. This SDK dials 127.0.0.1, so loopback host forms map to
     * the port; remote hosts are rejected cleanly. */
    {
        const char *local_raw = (argc > 1) ? argv[1] : getenv("ETUNNEL_LOCAL");
        if (!local_raw) local_raw = "3000";
        const char *colon = strrchr(local_raw, ':');
        if (colon) {
            size_t hl = (size_t)(colon - local_raw);
            if ((hl == 9 && strncmp(local_raw, "127.0.0.1", 9) == 0)
                || (hl == 9 && strncmp(local_raw, "localhost", 9) == 0)) {
                char port_s[8] = {0};
                size_t pl = strlen(colon + 1);
                if (pl >= sizeof(port_s)) pl = sizeof(port_s) - 1;
                memcpy(port_s, colon + 1, pl);
                g_local_port = atoi(port_s);
            } else {
                fprintf(stderr, "etunnel: ETUNNEL_LOCAL host \"%.*s\" is not supported (loopback only) - use 127.0.0.1:port\n", (int)hl, local_raw);
                exit(2);
            }
        } else {
            g_local_port = atoi(local_raw);
        }
        if (g_local_port < 1 || g_local_port > 65535) {
            fprintf(stderr, "etunnel: ETUNNEL_LOCAL \"%s\" must be a port (1-65535) or 127.0.0.1:port\n", local_raw);
            exit(2);
        }
    }
    /* with ETUNNEL_ROUTES set, argv[1]/ETUNNEL_LOCAL may stay absent (unused) */
    parse_routes(getenv("ETUNNEL_ROUTES"));
    /* edge liveness probe (PROTOCOL.md 3a): ETUNNEL_EDGE_PROBE_URL overrides
     * the probe base URL; ETUNNEL_EDGE_PROBE_INTERVAL is seconds (0 = 60s
     * default, negative = disabled). */
    {
        const char *u = getenv("ETUNNEL_EDGE_PROBE_URL");
        if (u && *u) {
            snprintf(g_edge_base, sizeof(g_edge_base), "%s", u);
            size_t l = strlen(g_edge_base);
            while (l > 0 && g_edge_base[l - 1] == '/') g_edge_base[--l] = 0;
        }
        const char *iv = getenv("ETUNNEL_EDGE_PROBE_INTERVAL");
        if (iv && *iv) {
            char *end = NULL;
            double secs = strtod(iv, &end);
            if (end == iv) {
                fprintf(stderr, "etunnel: ETUNNEL_EDGE_PROBE_INTERVAL \"%s\" is not a number; using the 60s default\n", iv);
            } else if (secs < 0) {
                g_edge_probe_enabled = 0;
            } else if (secs > 0) {
                g_edge_interval_ms = (long) (secs * 1000);
            }
        }
    }
    curl_global_init(CURL_GLOBAL_DEFAULT); /* serve threads and the edge probe share libcurl */
    #ifndef ETUNNEL_DEFAULT_SERVER
#define ETUNNEL_DEFAULT_SERVER "wss://t.etun.uk/tunnel"
#endif
    const char *server = getenv("ETUNNEL_SERVER") ?: ETUNNEL_DEFAULT_SERVER;

    lws_set_log_level(0, NULL);
    struct lws_context_creation_info info;
    memset(&info, 0, sizeof(info));
    info.port = CONTEXT_PORT_NO_LISTEN;
    info.protocols = protocols;
    info.options = LWS_SERVER_OPTION_DO_SSL_GLOBAL_INIT;
    info.fd_limit_per_thread = 1 + 1 + 1;
    struct lws_context *ctx = lws_create_context(&info);
    if (!ctx) return 1;

    /* parse ws[s]://host[:port]/path */
    char host[256] = {0}, path[256] = "/tunnel";
    int port = 443, ssl = 1;
    const char *hp = strstr(server, "://");
    if (hp) {
        hp += 3;
        const char *slash = strchr(hp, '/');
        size_t hlen = slash ? (size_t) (slash - hp) : strlen(hp);
        if (hlen > sizeof(host) - 1) hlen = sizeof(host) - 1;
        memcpy(host, hp, hlen);
        if (slash) snprintf(path, sizeof(path), "%s", slash);
        if (!strncmp(server, "ws://", 5)) { port = 80; ssl = 0; }
        char *colon = strrchr(host, ':');   /* an explicit port wins */
        if (colon && colon[1]) { *colon = 0; port = atoi(colon + 1); }
    }

    /* supervisor: connect, wait for the disconnect, back off, retry.
     * The client itself still prints TUNNEL_URL on every welcome frame, so a
     * reconnect re-announces the URL. ETUNNEL_RECONNECT=0 restores the old
     * single-attempt behaviour. */
    const char *rc = getenv("ETUNNEL_RECONNECT");
    int reconnect = !(rc && !strcmp(rc, "0"));
    long backoff_ms = 500;
    srand((unsigned) time(NULL));

    while (!g_stopped) {
        struct lws_client_connect_info cc;
        memset(&cc, 0, sizeof(cc));
        cc.context = ctx;
        cc.address = host;
        cc.port = port;
        cc.path = path;
        cc.host = host;
        /* No Origin header. SDK clients never send one; etunneld >= v1.7.29
         * rejects any Origin with 403 "browser-origin tunnels are not
         * supported" (server/session.go handleTunnelWS, #321), which made the
         * CLI unable to connect to real servers while the test fixture - not
         * checking Origin - kept the suite green. */
        cc.origin = NULL;
        cc.protocol = "etunnel-v1";
        if (ssl) cc.ssl_connection = LCCSCF_USE_SSL;

        long long t0 = now_ms();
        g_stop = 0;
        /* fresh connection: no stale close request from the previous tunnel's
         * probe, and the edge state starts over (joined in edge_probe_join) */
        g_edge_close_after_flush = 0;
        atomic_store(&g_edge_state, (int) ET_EDGE_UNKNOWN);
        struct lws *wsi = lws_client_connect_via_info(&cc);
        if (!wsi) {
            fprintf(stderr, "etunnel: connect to %s failed\n", server);
        } else {
            while (!g_stop && !g_stopped) {
                lws_service(ctx, 100);
                /* the close/error callback may have freed wsi above */
                if (!g_stop && !g_stopped) lws_callback_on_writable(wsi);
            }
        }
        /* the connection ended: stop and join the edge probe thread (#no leaks) */
        edge_probe_join();

        if (g_stopped) break;      /* SIGINT/SIGTERM: no reconnect */
        if (!reconnect) break;     /* ETUNNEL_RECONNECT=0: no reconnect */

        /* a connection that stayed up counts as a success: reset the backoff */
        if (now_ms() - t0 >= 1000) backoff_ms = 500;

        long wait_ms = (long) (backoff_ms * (0.8 + 0.4 * ((double) rand() / (double) RAND_MAX)));
        fprintf(stderr, "etunnel: disconnected, reconnecting in %ldms\n", wait_ms);
        while (wait_ms > 0 && !g_stopped) {  /* sliced: stay signal-responsive */
            struct timespec ts;
            long slice = wait_ms > 100 ? 100 : wait_ms;
            ts.tv_sec = slice / 1000;
            ts.tv_nsec = (slice % 1000) * 1000000L;
            nanosleep(&ts, NULL);
            wait_ms -= slice;
        }

        reset_streams();
        backoff_ms = backoff_ms * 2 > 30000 ? 30000 : backoff_ms * 2;
    }
    lws_context_destroy(ctx);
    return 0;
}

/* --- CLI loopback login (RFC 8252 style; server /auth/cli/ endpoints) ---
 *   etunnel_credentials *creds = et_login("https://t.etun.uk", NULL, 600);
 *   // creds->api_token / creds->subdomains[] / creds->plan — free with
 *   // et_login_free(creds). Persist and pass api_token as the token arg of
 *   // future et_connect calls.
 * Uses libcurl (already a dependency) for the two POSTs, json-c for the
 * exchange decode, and a plain socket for the one-shot loopback listener. */
#include <sys/socket.h>
#include <netinet/in.h>
#include <unistd.h>
#include <arpa/inet.h>

struct et_credentials {
    char api_token[256];
    char **subdomains;
    size_t n_subdomains;
    char plan[64];
};

void et_login_free(struct et_credentials *c) {
    if (!c) return;
    for (size_t i = 0; i < c->n_subdomains; i++) free(c->subdomains[i]);
    free(c->subdomains);
    free(c);
}

#define ET_LOGIN_MAX_BODY (1u << 20) /* 1 MiB: login responses are tiny */

static size_t et_curl_write_cb(char *ptr, size_t sz, size_t nm, void *ud) {
    grow_t *g = ud;
    size_t total = sz * nm;
    if (total > ET_LOGIN_MAX_BODY || g->len > ET_LOGIN_MAX_BODY - total) return 0;
    char *nd = realloc(g->data, g->len + total + 1);
    if (!nd) return 0;
    g->data = nd;
    memcpy(g->data + g->len, ptr, total);
    g->len += total;
    g->data[g->len] = 0;
    return total;
}

static char *et_post_json(const char *url, const char *body) {
    grow_t g = {0};
    CURL *h = curl_easy_init();
    if (!h) return NULL;
    struct curl_slist *hdrs = NULL;
    hdrs = curl_slist_append(hdrs, "Content-Type: application/json");
    curl_easy_setopt(h, CURLOPT_URL, url);
    curl_easy_setopt(h, CURLOPT_HTTPHEADER, hdrs);
    curl_easy_setopt(h, CURLOPT_POSTFIELDS, body);
    curl_easy_setopt(h, CURLOPT_WRITEFUNCTION, et_curl_write_cb);
    curl_easy_setopt(h, CURLOPT_WRITEDATA, &g);
    curl_easy_setopt(h, CURLOPT_TIMEOUT, 30L);
    CURLcode rc = curl_easy_perform(h);
    long code = 0;
    curl_easy_getinfo(h, CURLINFO_RESPONSE_CODE, &code);
    curl_slist_free_all(hdrs);
    curl_easy_cleanup(h);
    if (rc != CURLE_OK || code != 200) { free(g.data); return NULL; }
    if (!g.data) g.data = strdup("");
    return g.data;
}

static char *et_json_get_str(json_object *j, const char *key) {
    json_object *v = NULL;
    if (!json_object_object_get_ex(j, key, &v) || !json_object_is_type(v, json_type_string))
        return NULL;
    return (char *)json_object_get_string(v);
}

struct et_credentials *et_login(const char *server, void (*open_browser)(const char *), long timeout_secs) {
    if (!server || !*server) { fprintf(stderr, "etunnel: login: server required\n"); return NULL; }
    char base[512];
    snprintf(base, sizeof base, "%s", server);
    for (char *p = base + strlen(base) - 1; p >= base && *p == '/'; *p-- = '\0') {}

    int fd = socket(AF_INET, SOCK_STREAM, 0);
    if (fd < 0) return NULL;
    struct sockaddr_in a = {0};
    a.sin_family = AF_INET;
    a.sin_addr.s_addr = inet_addr("127.0.0.1");
    a.sin_port = 0;
    if (bind(fd, (struct sockaddr *)&a, sizeof a) < 0 || listen(fd, 1) < 0) { close(fd); return NULL; }
    struct sockaddr_in bound = {0};
    socklen_t bl = sizeof bound;
    getsockname(fd, (struct sockaddr *)&bound, &bl);
    int port = ntohs(bound.sin_port);

    char url[768], body[8192], *resp = NULL;
    snprintf(body, sizeof body, "{\"redirect_uri\":\"http://127.0.0.1:%d/callback\"}", port);
    snprintf(url, sizeof url, "%s/auth/cli/start", base);
    resp = et_post_json(url, body);
    if (!resp) { close(fd); fprintf(stderr, "etunnel: login: start failed\n"); return NULL; }
    json_object *jstart = json_tokener_parse(resp);
    char *auth_url = et_json_get_str(jstart, "auth_url");
    char *device_code = et_json_get_str(jstart, "device_code");
    if (!auth_url || !device_code) { json_object_put(jstart); free(resp); close(fd); return NULL; }

    int opened = 0;
    if (open_browser) { open_browser(auth_url); opened = 1; }
    if (!opened) {
        /* No shell: the auth URL is server-controlled, so a quote or $(...)
         * in it must never reach a command interpreter. */
        const char *bin = "/usr/bin/xdg-open";
#ifdef __APPLE__
        bin = "/usr/bin/open";
#endif
        pid_t pid = fork();
        if (pid == 0) {
            int devnull = open("/dev/null", O_RDWR);
            if (devnull >= 0) {
                dup2(devnull, 0);
                dup2(devnull, 1);
                dup2(devnull, 2);
                if (devnull > 2) close(devnull);
            }
            execl(bin, bin, auth_url, (char *)NULL);
            _exit(127);
        }
        opened = (pid > 0); /* fire-and-forget; URL printed if the opener fails */
    }
    if (!opened) fprintf(stderr, "etunnel: authorize in your browser: %s\n", auth_url);

    char code[512] = "";
    time_t deadline = time(NULL) + timeout_secs;
    while (!*code) {
        if (time(NULL) > deadline) { close(fd); fprintf(stderr, "etunnel: login timed out\n"); return NULL; }
        struct sockaddr_in ca; socklen_t cl = sizeof ca;
        struct timeval tv = {1, 0};
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof tv);
        int c = accept(fd, (struct sockaddr *)&ca, &cl);
        if (c < 0) continue;
        char req[4096] = "";
        ssize_t n = recv(c, req, sizeof req - 1, 0);
        (void) n;
        char *q = strchr(req, ' ');
        if (q) {
            char *e = strchr(q + 1, ' ');
            if (e) *e = '\0';
            char *kv = strchr(q, '?');
            if (kv) {
                char *dup = strdup(kv + 1);
                char *save = NULL;
                for (char *tok = strtok_r(dup, "&", &save); tok; tok = strtok_r(NULL, "&", &save)) {
                    if (strncmp(tok, "code=", 5) == 0) {
                        snprintf(code, sizeof code, "%s", tok + 5);
                        /* trivial percent-decode */
                        for (char *s = code, *d = code; *s; s++, d++) {
                            if (s[0] == '%' && s[1] && s[2]) {
                                int hex; sscanf(s + 1, "%2x", &hex);
                                *d = (char)hex; s += 2;
                            } else *d = *s;
                        }
                    }
                }
                free(dup);
            }
        }
        const char *page = "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>";
        dprintf(c, "HTTP/1.0 200 OK\r\nContent-Type: text/html; charset=utf-8\r\nContent-Length: %zu\r\nConnection: close\r\n\r\n%s", strlen(page), page);
        close(c);
    }
    close(fd);
    if (!*code) return NULL;

    snprintf(body, sizeof body, "{\"device_code\":\"%s\",\"code\":\"%s\"}", device_code, code);
    snprintf(url, sizeof url, "%s/auth/cli/exchange", base);
    free(resp);
    resp = et_post_json(url, body);
    json_object_put(jstart);
    if (!resp) { fprintf(stderr, "etunnel: login: exchange failed\n"); return NULL; }
    json_object *jex = json_tokener_parse(resp);
    char *tok = et_json_get_str(jex, "api_token");
    if (!tok || !*tok) { json_object_put(jex); free(resp); return NULL; }

    struct et_credentials *out = calloc(1, sizeof *out);
    snprintf(out->api_token, sizeof out->api_token, "%s", tok);
    snprintf(out->plan, sizeof out->plan, "%s", et_json_get_str(jex, "plan") ? et_json_get_str(jex, "plan") : "");
    json_object *subs = NULL;
    if (json_object_object_get_ex(jex, "subdomains", &subs) && json_object_is_type(subs, json_type_array)) {
        size_t n = json_object_array_length(subs);
        out->subdomains = calloc(n, sizeof(char *));
        for (size_t i = 0; i < n; i++) {
            json_object *el = json_object_array_get_idx(subs, i);
            out->subdomains[i] = strdup(json_object_get_string(el));
            out->n_subdomains++;
        }
    }
    json_object_put(jex);
    free(resp);
    return out;
}
