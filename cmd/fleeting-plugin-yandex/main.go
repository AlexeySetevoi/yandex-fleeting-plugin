package main

import (
	"os"
	"os/signal"
	"syscall"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"

	yandex "github.com/AlexeySetevoi/yandex-fleeting-plugin"
)

const parentCheckInterval = time.Second

func main() {
	// Сигналы остановки (SIGTERM от systemd и docker stop, SIGQUIT — мягкая
	// остановка раннера, SIGHUP — перечитывание конфига) приходят всей группе
	// процессов, а Go по умолчанию на них выходит. Плагин умирал раньше, чем
	// раннер вызовет Shutdown, и тот не успевал остановить фоновые watch и
	// закрыть SDK. Жизнью плагина управляет раннер (Shutdown, затем Kill),
	// поэтому сигналы игнорируем; SIGINT go-plugin игнорирует сам.
	signal.Ignore(syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGHUP)

	go exitWithParent(os.Getppid())

	plugin.Main(&yandex.InstanceGroup{}, yandex.Version)
}

// exitWithParent завершает плагин, если раннер умер, не остановив его (SIGKILL,
// OOM): сигналы мы игнорируем, и systemd ждал бы осиротевший процесс до
// TimeoutStopSec. Сравниваем с исходным родителем, а не с 1: в контейнере
// раннер сам может быть PID 1.
func exitWithParent(parent int) {
	for os.Getppid() == parent {
		time.Sleep(parentCheckInterval)
	}
	os.Exit(1)
}
