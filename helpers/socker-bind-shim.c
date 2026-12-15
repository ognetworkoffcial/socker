/*
 * socker-bind-shim — userspace port remapping for Socker containers.
 *
 * Loaded via LD_PRELOAD inside the container (works under proot with the
 * container's own dynamic loader). It intercepts bind() and rewrites
 * privileged (<1024) ports to the high port Socker relay expects, using the
 * SOCKER_SHIM_PORTS environment variable:
 *
 *     SOCKER_SHIM_PORTS=80:10080,443:10443
 *
 * Any bind() to port 80 becomes a bind() to 10080, so applications that
 * hard-code privileged ports still work on a rootless VPS. All other bind()
 * calls (port 0, unix sockets, unmapped ports) pass through untouched.
 *
 * Built with -nostdlib: no libc dependency, raw syscalls only, so the same
 * .so loads under glibc and musl images alike. Static binaries ignore
 * LD_PRELOAD entirely — Socker detects that case and warns instead.
 *
 * Part of Socker (https://socker.shivambroog.bond). License: MIT.
 */
#define _GNU_SOURCE

#include <stddef.h>
#include <stdint.h>

/* ---- raw syscalls (no libc) ------------------------------------------- */

#if defined(__x86_64__)
#define SYS_NR_BIND 49
static long sys3(long n, long a, long b, long c)
{
    long ret;
    register long r10 __asm__("r10") = 0;
    __asm__ volatile("syscall"
                     : "=a"(ret)
                     : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10)
                     : "rcx", "r11", "memory");
    return ret;
}
#elif defined(__aarch64__)
#define SYS_NR_BIND 200
static long sys3(long n, long a, long b, long c)
{
    long ret;
    register long x8 __asm__("x8") = n;
    register long x0 __asm__("x0") = a;
    register long x1 __asm__("x1") = b;
    register long x2 __asm__("x2") = c;
    __asm__ volatile("svc 0"
                     : "=r"(x0)
                     : "r"(x8), "r"(x0), "r"(x1), "r"(x2)
                     : "memory");
    ret = x0;
    return ret;
}
#else
#define SYS_NR_BIND -1
static long sys3(long n, long a, long b, long c)
{
    (void)n; (void)a; (void)b; (void)c;
    return -1L;
}
#endif

/* ---- minimal libc-free helpers ---------------------------------------- */

static size_t slen(const char *s)
{
    size_t n = 0;
    while (s && s[n])
        n++;
    return n;
}

static int scmp(const char *a, const char *b)
{
    while (*a && *b) {
        if (*a != *b)
            return (unsigned char)*a - (unsigned char)*b;
        a++;
        b++;
    }
    return (unsigned char)*a - (unsigned char)*b;
}

extern char **environ;

static const char *env_get(const char *key)
{
    size_t klen = slen(key);
    char **e = environ;
    if (!e)
        return NULL;
    for (; *e; e++) {
        const char *item = *e;
        size_t i = 0;
        while (item[i] && key[i] && item[i] == key[i])
            i++;
        if (i == klen && item[i] == '=')
            return item + i + 1;
    }
    return NULL;
}

/* ---- port mapping table ------------------------------------------------ */

#define MAX_MAPS 64

struct port_map {
    uint16_t from; /* container-privileged port */
    uint16_t to;   /* relay target high port */
};

static struct port_map g_maps[MAX_MAPS];
static int g_nmaps = -1; /* -1 = not parsed yet */

static uint16_t parse_u16(const char **p)
{
    uint16_t v = 0;
    const char *s = *p;
    while (*s >= '0' && *s <= '9') {
        if (v < 6553)
            v = (uint16_t)(v * 10 + (*s - '0'));
        else
            v = 65535;
        s++;
    }
    *p = s;
    return v;
}

static void parse_maps(void)
{
    g_nmaps = 0;
    const char *spec = env_get("SOCKER_SHIM_PORTS");
    if (!spec || !*spec)
        return;
    const char *p = spec;
    while (*p && g_nmaps < MAX_MAPS) {
        uint16_t from = parse_u16(&p);
        if (*p != ':')
            break;
        p++;
        uint16_t to = parse_u16(&p);
        if (from != 0 && to != 0) {
            g_maps[g_nmaps].from = from;
            g_maps[g_nmaps].to = to;
            g_nmaps++;
        }
        if (*p == ',')
            p++;
        else
            break;
    }
}

static uint16_t map_port(uint16_t port)
{
    if (g_nmaps < 0)
        parse_maps();
    for (int i = 0; i < g_nmaps; i++) {
        if (g_maps[i].from == port)
            return g_maps[i].to;
    }
    return 0;
}

/* ---- intercepted bind() ------------------------------------------------ */

struct sa_common {
    uint16_t family;
    uint16_t port_be; /* network byte order (offset 2 in both v4 and v6) */
};

static uint16_t bswap16(uint16_t v)
{
    return (uint16_t)(((v & 0xffu) << 8) | ((v >> 8) & 0xffu));
}

int bind(int fd, const void *addr, unsigned int addrlen)
{
    if (addr && addrlen >= 2) {
        const struct sa_common *sa = (const struct sa_common *)addr;
        /* AF_INET = 2, AF_INET6 = 10 */
        if (sa->family == 2 || sa->family == 10) {
            uint16_t host_port = bswap16(sa->port_be);
            uint16_t mapped = map_port(host_port);
            if (mapped != 0) {
                /* Copy the sockaddr so const-ness is respected and the
                 * caller's buffer is never mutated. */
                char buf[128];
                unsigned int copy = addrlen < sizeof(buf) ? addrlen : sizeof(buf);
                const char *src = (const char *)addr;
                for (unsigned int i = 0; i < copy; i++)
                    buf[i] = src[i];
                struct sa_common *rw = (struct sa_common *)buf;
                rw->port_be = bswap16(mapped);
                return (int)sys3(SYS_NR_BIND, (long)fd, (long)buf, (long)copy);
            }
        }
    }
    return (int)sys3(SYS_NR_BIND, (long)fd, (long)addr, (long)addrlen);
}

/* Silence "no entry point" concerns for a plain -shared object. */
int socker_shim_placeholder(void)
{
    return scmp("", "") == 0 && slen("") == 0;
}
