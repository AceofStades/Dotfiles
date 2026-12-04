#define _GNU_SOURCE
#include <arpa/inet.h>
#include <ctype.h>
#include <errno.h>
#include <fcntl.h>
#include <linux/capability.h>
#include <linux/prctl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <unistd.h>

#define MAX_NEXTHOPS 8
#define ECMP_TABLE "250"
#define PRIO_MAIN_SUPPRESS "15000"
#define PRIO_ECMP "20000"

typedef struct {
    char gw[INET6_ADDRSTRLEN];
    char dev[16];
} nexthop_t;

static int is_valid_dev(const char *s) {
    size_t len = strlen(s);
    if (len == 0 || len > 15) {
        return 0;
    }
    if (strcmp(s, ".") == 0 || strcmp(s, "..") == 0) {
        return 0;
    }
    for (size_t i = 0; i < len; i++) {
        unsigned char c = (unsigned char)s[i];
        if (!(isalnum(c) || c == '.' || c == '_' || c == '-')) {
            return 0;
        }
    }
    return 1;
}

static int parse_nexthop(const char *arg, int af, nexthop_t *out) {
    const char *at = strchr(arg, '@');
    if (!at || strchr(at + 1, '@') != NULL) {
        return 0;
    }
    size_t gw_len = (size_t)(at - arg);
    if (gw_len == 0 || gw_len >= sizeof(out->gw)) {
        return 0;
    }
    memcpy(out->gw, arg, gw_len);
    out->gw[gw_len] = '\0';

    const char *dev = at + 1;
    if (!is_valid_dev(dev)) {
        return 0;
    }
    snprintf(out->dev, sizeof(out->dev), "%s", dev);

    unsigned char buf[sizeof(struct in6_addr)];
    if (inet_pton(af, out->gw, buf) != 1) {
        return 0;
    }
    return 1;
}

static int raise_cap_net_admin(void) {
    if (geteuid() == 0) {
        return 0;
    }
    struct __user_cap_header_struct hdr;
    struct __user_cap_data_struct data[2];
    memset(&hdr, 0, sizeof(hdr));
    memset(data, 0, sizeof(data));
    hdr.version = _LINUX_CAPABILITY_VERSION_3;
    hdr.pid = 0;

    if (syscall(SYS_capget, &hdr, data) != 0) {
        perror("capget");
        return -1;
    }
    __u32 mask = CAP_TO_MASK(CAP_NET_ADMIN);
    int idx = CAP_TO_INDEX(CAP_NET_ADMIN);
    if ((data[idx].permitted & mask) == 0) {
        fprintf(stderr, "neko-ecmp-route: missing CAP_NET_ADMIN (install via neko-aggregate-install-ecmp)\n");
        return -1;
    }
    data[idx].effective |= mask;
    data[idx].inheritable |= mask;
    if (syscall(SYS_capset, &hdr, data) != 0) {
        perror("capset");
        return -1;
    }
    if (prctl(PR_CAP_AMBIENT, PR_CAP_AMBIENT_RAISE, CAP_NET_ADMIN, 0, 0) != 0) {
        perror("prctl(PR_CAP_AMBIENT_RAISE)");
        return -1;
    }
    return 0;
}

static int run_ip(char *const argv[], int quiet_stderr) {
    pid_t pid = fork();
    if (pid < 0) {
        perror("fork");
        return -1;
    }
    if (pid == 0) {
        if (quiet_stderr) {
            int devnull = open("/dev/null", O_WRONLY);
            if (devnull >= 0) {
                dup2(devnull, STDERR_FILENO);
                close(devnull);
            }
        }
        execv("/usr/bin/ip", argv);
        _exit(127);
    }
    int status = 0;
    while (waitpid(pid, &status, 0) < 0) {
        if (errno != EINTR) {
            perror("waitpid");
            return -1;
        }
    }
    if (!WIFEXITED(status)) {
        return -1;
    }
    return WEXITSTATUS(status);
}

static void delete_rule_all(const char *fam, const char *prio) {
    char *const argv[] = {
        "/usr/bin/ip", (char *)fam, "rule", "del", "priority", (char *)prio, NULL
    };
    for (int i = 0; i < 4; i++) {
        if (run_ip(argv, 1) != 0) {
            break;
        }
    }
}

static int clear_family(const char *fam) {
    delete_rule_all(fam, PRIO_ECMP);
    delete_rule_all(fam, PRIO_MAIN_SUPPRESS);
    char *const flush_argv[] = {
        "/usr/bin/ip", (char *)fam, "route", "flush", "table", ECMP_TABLE, NULL
    };
    int rc = run_ip(flush_argv, 1);
    /* ENOENT/254 is normal if table 250 has no routes yet */
    (void)rc;
    return 0;
}

static int apply_family(const char *fam, int is_v6, const nexthop_t *nhs, int count) {
    if (count < 2) {
        return clear_family(fam);
    }

    char *argv[64];
    int argc = 0;
    argv[argc++] = "/usr/bin/ip";
    argv[argc++] = (char *)fam;
    argv[argc++] = "route";
    argv[argc++] = "replace";
    argv[argc++] = "default";
    argv[argc++] = "table";
    argv[argc++] = ECMP_TABLE;

    for (int i = 0; i < count; i++) {
        argv[argc++] = "nexthop";
        argv[argc++] = "via";
        argv[argc++] = (char *)nhs[i].gw;
        argv[argc++] = "dev";
        argv[argc++] = (char *)nhs[i].dev;
        argv[argc++] = "weight";
        argv[argc++] = "1";
        if (!is_v6) {
            argv[argc++] = "onlink";
        }
    }
    argv[argc] = NULL;

    if (run_ip(argv, 0) != 0) {
        return -1;
    }

    delete_rule_all(fam, PRIO_ECMP);
    delete_rule_all(fam, PRIO_MAIN_SUPPRESS);

    char *const suppress_argv[] = {
        "/usr/bin/ip", (char *)fam, "rule", "add", "priority", PRIO_MAIN_SUPPRESS,
        "lookup", "main", "suppress_prefixlength", "0", NULL
    };
    if (run_ip(suppress_argv, 0) != 0) {
        return -1;
    }

    char *const ecmp_argv[] = {
        "/usr/bin/ip", (char *)fam, "rule", "add", "priority", PRIO_ECMP,
        "lookup", ECMP_TABLE, NULL
    };
    if (run_ip(ecmp_argv, 0) != 0) {
        return -1;
    }
    return 0;
}

static void usage(void) {
    fprintf(stderr, "Usage: neko-ecmp-route clear | apply [--v4 gw@dev]... [--v6 gw@dev]...\n");
}

int main(int argc, char **argv) {
    if (argc < 2) {
        usage();
        return 2;
    }

    if (strcmp(argv[1], "clear") == 0) {
        if (argc != 2) {
            usage();
            return 2;
        }
        if (raise_cap_net_admin() != 0) {
            return 1;
        }
        clear_family("-4");
        clear_family("-6");
        return 0;
    }

    if (strcmp(argv[1], "apply") != 0) {
        usage();
        return 2;
    }

    nexthop_t v4[MAX_NEXTHOPS];
    nexthop_t v6[MAX_NEXTHOPS];
    int v4_count = 0;
    int v6_count = 0;

    for (int i = 2; i < argc; i++) {
        if (strcmp(argv[i], "--v4") == 0) {
            if (i + 1 >= argc || v4_count >= MAX_NEXTHOPS) {
                usage();
                return 2;
            }
            if (!parse_nexthop(argv[++i], AF_INET, &v4[v4_count])) {
                fprintf(stderr, "neko-ecmp-route: invalid --v4 nexthop '%s'\n", argv[i]);
                return 2;
            }
            v4_count++;
        } else if (strcmp(argv[i], "--v6") == 0) {
            if (i + 1 >= argc || v6_count >= MAX_NEXTHOPS) {
                usage();
                return 2;
            }
            if (!parse_nexthop(argv[++i], AF_INET6, &v6[v6_count])) {
                fprintf(stderr, "neko-ecmp-route: invalid --v6 nexthop '%s'\n", argv[i]);
                return 2;
            }
            v6_count++;
        } else {
            usage();
            return 2;
        }
    }

    if (raise_cap_net_admin() != 0) {
        return 1;
    }
    if (apply_family("-4", 0, v4, v4_count) != 0) {
        return 1;
    }
    if (apply_family("-6", 1, v6, v6_count) != 0) {
        return 1;
    }
    return 0;
}
