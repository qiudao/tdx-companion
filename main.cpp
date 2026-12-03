#include <QApplication>
#include "mainwindow.h"

int main(int argc, char *argv[]) {
    QApplication app(argc, argv);
    app.setApplicationName("tdx_companion");
    app.setQuitOnLastWindowClosed(false);
    MainWindow w;
    Q_UNUSED(w);
    return app.exec();
}
