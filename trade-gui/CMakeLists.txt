cmake_minimum_required(VERSION 3.20)
project(tdx_trade_gui LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_AUTOMOC ON)

find_package(Qt6 REQUIRED COMPONENTS Widgets)

add_executable(tdx_trade_gui MACOSX_BUNDLE
    main.cpp
    TradeWindow.h
    TradeWindow.cpp
)

set_target_properties(tdx_trade_gui PROPERTIES
    MACOSX_BUNDLE_BUNDLE_NAME "TDX Trade"
    MACOSX_BUNDLE_GUI_IDENTIFIER "win.aimusic.tdx-trade-gui"
    MACOSX_BUNDLE_SHORT_VERSION_STRING "1.0.0"
    OUTPUT_NAME "tdx-trade-gui"
)

target_link_libraries(tdx_trade_gui PRIVATE Qt6::Widgets)
