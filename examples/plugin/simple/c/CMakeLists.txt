cmake_minimum_required(VERSION 3.16)
project(cliproxy_simple_c C)

option(CPA_V2_ONLY "Omit legacy plugin entry" OFF)
add_library(cliproxy_simple_c SHARED src/binary.c)
if(NOT CPA_V2_ONLY)
    target_sources(cliproxy_simple_c PRIVATE src/plugin.c)
endif()
add_subdirectory(../../../../sdk/pluginabi/v2/c cpa_binding)
target_link_libraries(cliproxy_simple_c PRIVATE cliproxy_abi_v2)
set_target_properties(cliproxy_simple_c PROPERTIES
    OUTPUT_NAME "simple-c"
    PREFIX ""
)
