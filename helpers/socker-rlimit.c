/*
 * socker-rlimit — apply ulimit-style resource limits, then exec the command.
 *
 * Usage: socker-rlimit --fsize=BYTES --nofile=N --nproc=N --core=N -- cmd args...
 *
 * Every supported key maps to one POSIX rlimit. Both soft and hard limits are
 * set when permitted; a non-root process can never raise a hard limit above
 * the inherited one, so in that case only the soft limit is lowered and a
 * warning is printed to stderr.
 *
 * This is part of Socker (https://socker.shivambroog.bond) — non-root
 * container system. License: GPL-2.0-or-later (matches cpulimit).
 */
#define _GNU_SOURCE
#include <errno.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <unistd.h>

struct entry {
    const char *name;
    int resource;
};

static const struct entry table[] = {
    {"fsize",  RLIMIT_FSIZE},
    {"nofile", RLIMIT_NOFILE},
    {"nproc",  RLIMIT_NPROC},
    {"core",   RLIMIT_CORE},
    {"cpu",    RLIMIT_CPU},
    {"as",     RLIMIT_AS},
    {"stack",  RLIMIT_STACK},
    {"msgqueue", RLIMIT_MSGQUEUE},
    {"locks",  RLIMIT_LOCKS},
    {"sigpending", RLIMIT_SIGPENDING},
    {NULL, -1}
};

static void warn(const char *fmt, ...)
{
    va_list ap;
    fputs("socker-rlimit: ", stderr);
    va_start(ap, fmt);
    vfprintf(stderr, fmt, ap);
    va_end(ap);
    fputc('\n', stderr);
}

static int apply_one(const struct entry *e, unsigned long long want)
{
    struct rlimit cur, next;
    if (getrlimit(e->resource, &cur) != 0) {
        warn("%s: getrlimit failed: %s", e->name, strerror(errno));
        return -1;
    }
    next.rlim_cur = (rlim_t)want;
    next.rlim_max = (rlim_t)want;
    if ((unsigned long long)cur.rlim_max != RLIM_INFINITY &&
        (unsigned long long)want > (unsigned long long)cur.rlim_max) {
        /* Non-root cannot raise the hard limit. Lower soft only. */
        next.rlim_cur = cur.rlim_max;
        next.rlim_max = cur.rlim_max;
        warn("%s: hard limit is %llu, cannot raise it (non-root); "
             "soft limit set to %llu", e->name,
             (unsigned long long)cur.rlim_max, (unsigned long long)cur.rlim_max);
    }
    if (setrlimit(e->resource, &next) != 0) {
        warn("%s: setrlimit failed: %s", e->name, strerror(errno));
        return -1;
    }
    return 0;
}

int main(int argc, char **argv)
{
    int i = 1;
    int errors = 0;

    for (; i < argc; i++) {
        if (strcmp(argv[i], "--") == 0) {
            i++;
            break;
        }
        char *arg = argv[i];
        if (arg[0] != '-' || arg[1] != '-') {
            warn("expected --key=value before --, got '%s'", arg);
            return 2;
        }
        char *eq = strchr(arg + 2, '=');
        if (!eq) {
            warn("expected --key=value, got '%s'", arg);
            return 2;
        }
        *eq = '\0';
        const char *key = arg + 2;
        char *end = NULL;
        errno = 0;
        unsigned long long val = strtoull(eq + 1, &end, 10);
        if (errno != 0 || end == eq + 1 || (end && *end != '\0')) {
            warn("%s: invalid numeric value '%s'", key, eq + 1);
            return 2;
        }
        const struct entry *e;
        for (e = table; e->name != NULL; e++) {
            if (strcmp(e->name, key) == 0)
                break;
        }
        if (e->name == NULL) {
            warn("unsupported limit '%s'", key);
            return 2;
        }
        errors += (apply_one(e, val) != 0);
    }

    if (i >= argc) {
        warn("no command given after --");
        return 2;
    }
    if (errors > 0)
        warn("%d limit(s) could not be applied exactly; continuing", errors);

    execvp(argv[i], &argv[i]);
    warn("exec %s failed: %s", argv[i], strerror(errno));
    return errno == ENOENT ? 127 : 126;
}
