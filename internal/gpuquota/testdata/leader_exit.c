// The thread-group leader exits first while another thread lives on for
// the number of milliseconds in argv[1]. The process is not dead until that
// thread exits, and a pidfd must not say otherwise.
#include <pthread.h>
#include <stdlib.h>
#include <unistd.h>

static void *linger(void *arg) {
    usleep((useconds_t)(long)arg * 1000);
    return NULL;
}

int main(int argc, char **argv) {
    long ms = argc > 1 ? atol(argv[1]) : 1000;
    pthread_t t;
    if (pthread_create(&t, NULL, linger, (void *)ms) != 0) return 1;
    pthread_exit(NULL);
}
