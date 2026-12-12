# Host tests for the firmware's portable C modules: no ESP-IDF needed.
#   make -C hardware/hid-dongle/test
CC ?= cc
CFLAGS ?= -std=c11 -O1 -g -Wall -Wextra -Wno-unused-parameter -Werror -fsanitize=address,undefined
SRC := ../main/proto.c ../main/pointer.c ../main/keymap.c ../main/auth.c ../main/sha256.c ../main/engine.c ../main/hid_desc.c

.PHONY: test clean
test: run_tests
	./run_tests ../spec

run_tests: test_main.c $(SRC) $(wildcard ../main/*.h)
	$(CC) $(CFLAGS) -I../main -o $@ test_main.c $(SRC)

clean:
	rm -f run_tests
