/* Minimal IXML stand-in used by unit tests. */

#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef int ret_t;
typedef void *fake_dev_t;

static int g_init_fail;
static int g_inited;
static int g_init_calls;
static int g_shutdown_calls;

static void refresh_flags(void)
{
	g_init_fail = getenv("IXML_FAKE_INIT_FAIL") != NULL;
}

#ifdef IXML_FAKE_NVML_ONLY
#define INIT_SYM nvmlInit
#define SHUTDOWN_SYM nvmlShutdown
#define ERROR_SYM nvmlErrorString
#define DRIVER_SYM nvmlSystemGetDriverVersion
#define VERSION_SYM nvmlSystemGetNVMLVersion
#define COUNT_SYM nvmlDeviceGetCount
#define HANDLE_SYM nvmlDeviceGetHandleByIndex
#define NAME_SYM nvmlDeviceGetName
#define UUID_SYM nvmlDeviceGetUUID
#define SERIAL_SYM nvmlDeviceGetSerial
#define PCI_SYM nvmlDeviceGetPciInfo
#define POWER_SYM nvmlDeviceGetPowerUsage
#define PCIE_GEN_SYM nvmlDeviceGetCurrPcieLinkGeneration
#define PCIE_WIDTH_SYM nvmlDeviceGetCurrPcieLinkWidth
#define PCIE_THR_SYM nvmlDeviceGetPcieThroughput
#define TEMP_SYM nvmlDeviceGetTemperature
#define FAN_SYM nvmlDeviceGetFanSpeed
#define UTIL_SYM nvmlDeviceGetUtilizationRates
#define MEM_SYM nvmlDeviceGetMemoryInfo
#define CLOCK_SYM nvmlDeviceGetClockInfo
#define ECC_SYM nvmlDeviceGetTotalEccErrors
#else
#define INIT_SYM ixmlInit
#define SHUTDOWN_SYM ixmlShutdown
#define ERROR_SYM ixmlErrorString
#define DRIVER_SYM ixmlSystemGetDriverVersion
#define VERSION_SYM ixmlSystemGetIXMLVersion
#define COUNT_SYM ixmlDeviceGetCount
#define HANDLE_SYM ixmlDeviceGetHandleByIndex
#define NAME_SYM ixmlDeviceGetName
#define UUID_SYM ixmlDeviceGetUUID
#define SERIAL_SYM ixmlDeviceGetSerial
#define PCI_SYM ixmlDeviceGetPciInfo
#define POWER_SYM ixmlDeviceGetPowerUsage
#define PCIE_GEN_SYM ixmlDeviceGetCurrPcieLinkGeneration
#define PCIE_WIDTH_SYM ixmlDeviceGetCurrPcieLinkWidth
#define PCIE_THR_SYM ixmlDeviceGetPcieThroughput
#define TEMP_SYM ixmlDeviceGetTemperature
#define FAN_SYM ixmlDeviceGetFanSpeed
#define UTIL_SYM ixmlDeviceGetUtilizationRates
#define MEM_SYM ixmlDeviceGetMemoryInfo
#define CLOCK_SYM ixmlDeviceGetClockInfo
#define ECC_SYM ixmlDeviceGetTotalEccErrors
#endif

ret_t INIT_SYM(void)
{
	refresh_flags();
	g_init_calls++;
	if (g_init_fail)
		return 1;
	g_inited = 1;
	return 0;
}

ret_t SHUTDOWN_SYM(void)
{
	g_shutdown_calls++;
	g_inited = 0;
	return 0;
}

const char *ERROR_SYM(ret_t code)
{
	(void)code;
	return "fake";
}

ret_t DRIVER_SYM(char *version, unsigned int length)
{
	if (!g_inited)
		return 1;
	strncpy(version, "fake-driver", length);
	return 0;
}

ret_t VERSION_SYM(char *version, unsigned int length)
{
	if (!g_inited)
		return 1;
	strncpy(version, "fake-sdk", length);
	return 0;
}

ret_t COUNT_SYM(unsigned int *count)
{
	if (!g_inited)
		return 1;
	*count = 2;
	return 0;
}

ret_t HANDLE_SYM(unsigned int index, fake_dev_t *device)
{
	if (!g_inited)
		return 1;
	if (index > 1)
		return 2;
	*device = (fake_dev_t)(uintptr_t)(index + 1);
	return 0;
}

ret_t NAME_SYM(fake_dev_t device, char *name, unsigned int length)
{
	(void)device;
	strncpy(name, "Fake GPU", length);
	return 0;
}

ret_t UUID_SYM(fake_dev_t device, char *uuid, unsigned int length)
{
	(void)device;
	strncpy(uuid, "GPU-fake", length);
	return 0;
}

ret_t SERIAL_SYM(fake_dev_t device, char *serial, unsigned int length)
{
	(void)device;
	strncpy(serial, "serial-fake", length);
	return 0;
}

ret_t PCI_SYM(fake_dev_t device, void *pci)
{
	(void)device;
	(void)pci;
	return 3; /* not supported */
}

ret_t POWER_SYM(fake_dev_t device, unsigned int *power)
{
	(void)device;
	*power = 40;
	return 0;
}

ret_t PCIE_GEN_SYM(fake_dev_t device, unsigned int *gen)
{
	(void)device;
	*gen = 4;
	return 0;
}

ret_t PCIE_WIDTH_SYM(fake_dev_t device, unsigned int *width)
{
	(void)device;
	*width = 16;
	return 0;
}

ret_t PCIE_THR_SYM(fake_dev_t device, unsigned int counter, unsigned int *value)
{
	(void)device;
	(void)counter;
	*value = 0;
	return 0;
}

ret_t TEMP_SYM(fake_dev_t device, unsigned int sensor, unsigned int *temp)
{
	(void)device;
	(void)sensor;
	*temp = 44;
	return 0;
}

#ifndef IXML_FAKE_OMIT_FAN
ret_t FAN_SYM(fake_dev_t device, unsigned int *speed)
{
	(void)device;
	(void)speed;
	return 3;
}
#endif

ret_t UTIL_SYM(fake_dev_t device, void *util)
{
	(void)device;
	(void)util;
	return 0;
}

ret_t MEM_SYM(fake_dev_t device, void *mem)
{
	(void)device;
	(void)mem;
	return 0;
}

ret_t CLOCK_SYM(fake_dev_t device, unsigned int type, unsigned int *clock)
{
	(void)device;
	if (type == 0 || type == 3)
		return 3;
	*clock = 1500;
	return 0;
}

ret_t ECC_SYM(fake_dev_t device, unsigned int error_type, unsigned int counter, unsigned long long *count)
{
	(void)device;
	(void)error_type;
	(void)counter;
	*count = 0;
	return 0;
}

int fake_init_calls(void) { return g_init_calls; }
int fake_shutdown_calls(void) { return g_shutdown_calls; }
