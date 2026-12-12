// Host harness for bpf/eexist.h: prints the action for each case.
#include <stdio.h>
typedef unsigned long long __u64;
#include "../../../bpf/eexist.h"

int main(void)
{
    printf("vanished=%d\n", eexist_decide(0, 0, 100));
    printf("same=%d\n", eexist_decide(1, 100, 100));
    printf("older_stored=%d\n", eexist_decide(1, 50, 100));
    printf("newer_stored=%d\n", eexist_decide(1, 200, 100));
    return 0;
}
