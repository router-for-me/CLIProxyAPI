#include "../cliproxy_v2.h"
#include <stdlib.h>
void *cpa_alloc(size_t size);
void *cpa_call_address(void);
void *cpa_shutdown_address(void);
int32_t cpa_init_call(void*,void*,void*);
int32_t cpa_invoke(void*,uint64_t,uint32_t,void*,uint64_t);
int32_t cpa_respond(void*,uint64_t,void*);
void cpa_stop(void*,uint64_t);
int cpa_on_stack(void);
