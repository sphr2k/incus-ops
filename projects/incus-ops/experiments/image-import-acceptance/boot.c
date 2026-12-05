#include <efi.h>
#include <efilib.h>

#ifndef FIXTURE_REVISION
#define FIXTURE_REVISION 1
#endif

static void serial(const char *text)
{
    while (*text) {
        UINT8 ready;
        do {
            __asm__ volatile ("inb %1, %0" : "=a"(ready) : "Nd"((UINT16)0x3fd));
        } while (!(ready & 0x20));
        __asm__ volatile ("outb %0, %1" :: "a"(*text++), "Nd"((UINT16)0x3f8));
    }
}

EFI_STATUS efi_main(EFI_HANDLE image, EFI_SYSTEM_TABLE *system)
{
    EFI_LOADED_IMAGE *loaded;
    EFI_FILE_IO_INTERFACE *filesystem;
    EFI_FILE_HANDLE root, marker;
    UINT32 value = 0;
    UINTN size = sizeof(value);
    EFI_STATUS status;

    InitializeLib(image, system);
    status = uefi_call_wrapper(BS->HandleProtocol, 3, image, &LoadedImageProtocol, &loaded);
    if (EFI_ERROR(status))
        goto fail;
    status = uefi_call_wrapper(BS->HandleProtocol, 3, loaded->DeviceHandle, &FileSystemProtocol, &filesystem);
    if (EFI_ERROR(status))
        goto fail;
    status = uefi_call_wrapper(filesystem->OpenVolume, 2, filesystem, &root);
    if (EFI_ERROR(status))
        goto fail;
    status = uefi_call_wrapper(root->Open, 5, root, &marker, L"\\PROOF.DAT", EFI_FILE_MODE_READ, 0);
    if (!EFI_ERROR(status)) {
        status = uefi_call_wrapper(marker->Read, 3, marker, &size, &value);
        uefi_call_wrapper(marker->Close, 1, marker);
        if (EFI_ERROR(status) || size != sizeof(value) || value != 0x77494d47)
            goto fail;
        serial("INCUS77 ROOT MARKER RETAINED\r\n");
    } else if (status == EFI_NOT_FOUND) {
        status = uefi_call_wrapper(root->Open, 5, root, &marker, L"\\PROOF.DAT",
                                   EFI_FILE_MODE_CREATE | EFI_FILE_MODE_READ | EFI_FILE_MODE_WRITE, 0);
        if (EFI_ERROR(status))
            goto fail;
        value = 0x77494d47;
        status = uefi_call_wrapper(marker->Write, 3, marker, &size, &value);
        if (!EFI_ERROR(status))
            status = uefi_call_wrapper(marker->Flush, 1, marker);
        uefi_call_wrapper(marker->Close, 1, marker);
        if (EFI_ERROR(status) || size != sizeof(value))
            goto fail;
        serial("INCUS77 ROOT MARKER CREATED\r\n");
    } else {
        goto fail;
    }
    uefi_call_wrapper(root->Close, 1, root);

#if FIXTURE_REVISION == 1
    serial("INCUS77 BOOT REVISION 1\r\n");
#else
    serial("INCUS77 BOOT REVISION 2\r\n");
#endif
    for (;;)
        uefi_call_wrapper(BS->Stall, 1, 1000000);

fail:
    serial("INCUS77 FIXTURE ERROR\r\n");
    return EFI_ABORTED;
}
