/* Minimal IXML stand-in used by unit and integration tests. */

#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

typedef int ret_t;
typedef void *fake_dev_t;

struct fake_pci {
	char busIdLegacy[16];
	unsigned int domain;
	unsigned int bus;
	unsigned int device;
	unsigned int pciDeviceId;
	unsigned int pciSubSystemId;
	char busId[32];
};

static int g_init_fail;
static int g_inited;
static int g_init_calls;
static int g_shutdown_calls;
static int g_power_calls;
static int g_temp_calls;

static unsigned int fake_device_count(void)
{
	const char *value = getenv("IXML_FAKE_COUNT");
	if (value == NULL || value[0] == '\0')
		return 2;
	return (unsigned int)atoi(value);
}

static unsigned int fake_index(fake_dev_t device)
{
	return (unsigned int)(uintptr_t)device - 1;
}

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
#ifdef IXML_FAKE_PCI_LEGACY
#define PCI_SYM nvmlDeviceGetPciInfo
#else
#define PCI_SYM nvmlDeviceGetPciInfo_v3
#endif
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
#ifdef IXML_FAKE_PCI_LEGACY
#define PCI_SYM ixmlDeviceGetPciInfo
#else
#define PCI_SYM ixmlDeviceGetPciInfo_v3
#endif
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
	if (getenv("IXML_FAKE_REINIT_FAIL") != NULL && g_init_calls > 1)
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
	if (getenv("IXML_FAKE_COUNT_PERM_AFTER_REINIT") != NULL && g_init_calls >= 2)
		return 4;
	*count = fake_device_count();
	return 0;
}

ret_t HANDLE_SYM(unsigned int index, fake_dev_t *device)
{
	if (!g_inited)
		return 1;
	if (index >= fake_device_count())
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
	unsigned int index = fake_index(device);
	const char *swap = getenv("IXML_FAKE_SWAP_UUID");
	const char *swap_after = getenv("IXML_FAKE_SWAP_UUID_AFTER_REINIT");
	if (swap != NULL || (swap_after != NULL && g_init_calls >= 2))
		index = fake_device_count() - 1 - index;
	snprintf(uuid, length, "GPU-fake-%u", index);
	return 0;
}

ret_t SERIAL_SYM(fake_dev_t device, char *serial, unsigned int length)
{
	if (getenv("IXML_FAKE_SERIAL_PERM") != NULL)
		return 4;
	(void)device;
	strncpy(serial, "serial-fake", length);
	return 0;
}

ret_t PCI_SYM(fake_dev_t device, void *pci)
{
	struct fake_pci *info = pci;
	unsigned int index = fake_index(device);

	if (getenv("IXML_FAKE_PCI_PERM") != NULL)
		return 4;

	memset(info, 0, sizeof(*info));
	info->domain = 0;
	info->bus = 1 + index;
	info->device = 0;
#ifdef IXML_FAKE_PCI_LEGACY
	snprintf(info->busIdLegacy, sizeof(info->busIdLegacy), "0000:%02X:00.0", info->bus);
#else
	snprintf(info->busId, sizeof(info->busId), "00000000:%02X:00.0", info->bus);
	snprintf(info->busIdLegacy, sizeof(info->busIdLegacy), "0000:%02X:00.0", info->bus);
#endif
	return 0;
}

ret_t POWER_SYM(fake_dev_t device, unsigned int *power)
{
	unsigned int index = fake_index(device);

	g_power_calls++;
	if (getenv("IXML_FAKE_POWER_PERM") != NULL && index == 0)
		return 4;
	if (getenv("IXML_FAKE_POWER_PERM_AFTER_REINIT") != NULL && g_init_calls >= 2 && index == 0)
		return 4;
	if (getenv("IXML_FAKE_POWER_NS_AFTER_REINIT") != NULL && g_init_calls >= 2 && index == 0)
		return 3;
	if (getenv("IXML_FAKE_POWER_UNINIT_ONCE") != NULL && g_power_calls == 1)
		return 1;
	if (getenv("IXML_FAKE_POWER_FAIL_UUID") != NULL) {
		const char *swap = getenv("IXML_FAKE_SWAP_UUID");
		unsigned int uuid_index = index;
		if (swap != NULL)
			uuid_index = fake_device_count() - 1 - index;
		if (uuid_index == 0)
			return 4;
	}
	*power = 40 + index;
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
	g_temp_calls++;
	if (getenv("IXML_FAKE_TEMP_UNINIT_ONCE") != NULL && g_temp_calls == 1)
		return 1;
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
