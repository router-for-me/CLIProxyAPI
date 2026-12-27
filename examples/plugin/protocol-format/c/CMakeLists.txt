cmake_minimum_required(VERSION 3.16)
project(cliproxy_protocol_format_c C)

option(CPA_V2_ONLY "Omit legacy plugin entry" OFF)
add_library(cliproxy_protocol_format_c SHARED src/binary.c)
if(NOT CPA_V2_ONLY)
    target_sources(cliproxy_protocol_format_c PRIVATE src/plugin.c)
endif()
set_target_properties(cliproxy_protocol_format_c PROPERTIES
    OUTPUT_NAME "protocol-format-c"
    PREFIX ""
)
