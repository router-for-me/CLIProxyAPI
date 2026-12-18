cmake_minimum_required(VERSION 3.16)
project(cliproxy_usage_c C)

option(CPA_V2_ONLY "Omit legacy plugin entry" OFF)
add_library(cliproxy_usage_c SHARED src/binary.c)
if(NOT CPA_V2_ONLY)
    target_sources(cliproxy_usage_c PRIVATE src/plugin.c)
endif()
set_target_properties(cliproxy_usage_c PROPERTIES
    OUTPUT_NAME "usage-c"
    PREFIX ""
)
