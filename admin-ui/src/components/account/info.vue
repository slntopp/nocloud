<template>
  <v-card elevation="0" color="background-light" class="pa-4">
    <div style="position: relative">
      <admin-notes-pinned :notes="account.adminNotes" />
    </div>

    <div class="actions">
      <div class="d-flex justify-end mt-1 align-center flex-wrap">
        <hint-btn hint="Create transaction">
          <v-btn
            :class="viewport < 600 ? 'ma-0' : 'ma-1'"
            :size="viewport < 600 ? 'small' : undefined"
            :to="{
              name: 'Transactions create',
              query: {
                account: account.uuid,
              },
            }"
          >
            <v-icon>mdi-abacus</v-icon>
          </v-btn>
        </hint-btn>

        <hint-btn hint="Create instance">
          <v-btn
            :class="viewport < 600 ? 'ma-0' : 'ma-1'"
            :size="viewport < 600 ? 'small' : undefined"
            :disabled="isLocked"
            :to="{
              name: 'Instance create',
              query: {
                accountId: account.uuid,
                type: 'ione',
              },
            }"
          >
            <v-icon>mdi-server</v-icon>
          </v-btn>
        </hint-btn>

        <hint-btn
          v-for="button in stateButtons"
          :key="button.title"
          :hint="button.hint"
        >
          <confirm-dialog
            @confirm="
              button.method
                ? button.method()
                : changeStatus(button.newStatusValue)
            "
          >
            <v-btn
              :loading="button.newStatusValue === statusChangeValue"
              :size="viewport < 600 ? 'small' : undefined"
              class="mr-2"
            >
              <v-icon>{{ button.icon }}</v-icon>
            </v-btn>
          </confirm-dialog>
        </hint-btn>
        <hint-btn hint="Create invoice">
          <v-chip @click="openInvoice" class="ma-1" color="primary" variant="outlined"
            >Balance: {{ account.balance?.toFixed(2) || 0 }}
            {{ account.currency?.code }}</v-chip
          >
        </hint-btn>
        <account-grade :account="account" />
      </div>
    </div>

    <v-row>
      <v-col lg="2" md="4" sm="6" cols="12">
        <v-text-field v-model="uuid" readonly label="UUID" />
      </v-col>
      <v-col lg="2" md="4" sm="6" cols="12">
        <v-text-field v-model="title" label="name">
          <template v-slot:append-inner>
            <login-in-account-icon :uuid="account.uuid" />
          </template>
        </v-text-field>
      </v-col>
      <v-col lg="2" md="4" sm="6" cols="12">
        <v-select
          :items="accountGroups"
          v-model="accountGroup"
          item-title="title"
          item-value="uuid"
          label="Account Group"
          clearable
        >
          <template v-slot:item="{ internalItem: item, props: itemProps }">
            <v-list-item v-bind="itemProps">
              <template v-slot:prepend>
                <div
                  :style="{ backgroundColor: item.raw.color }"
                  class="box-color"
                ></div>
              </template>
            </v-list-item>
          </template>

          <template v-slot:selection="{ internalItem: item }">
            <template v-if="item.raw && typeof item.raw === 'object'">
              <div
                :style="{ backgroundColor: item.raw.color }"
                class="box-color"
              ></div>
              {{ item.title }}
            </template>
          </template>
        </v-select>
      </v-col>
      <v-col lg="2" md="4" sm="6" cols="12">
        <v-select
          :items="gradeItems"
          v-model="gradeOverride"
          label="Grade"
          placeholder="By payments"
          persistent-placeholder
          clearable
          hint="Set by hand, otherwise counted from payments"
        />
      </v-col>
      <v-col lg="2" md="4" sm="6" cols="12">
        <v-select
          :readonly="isCurrencyReadonly"
          :items="currencies"
          v-model="currency"
          item-title="title"
          return-object
          item-value="id"
          label="currency"
        />
      </v-col>

      <v-col lg="2" md="4" sm="6" cols="12">
        <v-text-field v-model="taxRate" label="tax rate" suffix="%" />
      </v-col>

      <v-col
        lg="3"
        md="4"
        sm="6"
        cols="12"
        class="d-flex justify-start align-center"
      >
        <span class="mr-2 text-no-wrap"> Phone verified </span>
        <v-switch
          v-model="phoneVerified"
          class="flex-grow-0"
          hide-details
          @update:model-value="onPhoneVerifiedChange"
        >
          <template v-slot:label>
            <span class="text-no-wrap">
              {{ phoneVerified ? "Verified" : "Not verified" }}
            </span>
          </template>
        </v-switch>
      </v-col>

      <v-col v-if="account.accountOwner" lg="2" md="4" sm="6" cols="12">
        <v-text-field
          readonly
          :model-value="owners[account.accountOwner]?.title || account.accountOwner"
          label="Main account"
          hint="This account is a subaccount of it"
        >
          <template v-slot:append-inner>
            <router-link
              :to="{ name: 'Account', params: { accountId: account.accountOwner } }"
              title="Open the main account"
            >
              <v-icon>mdi-open-in-new</v-icon>
            </router-link>
          </template>
        </v-text-field>
      </v-col>
    </v-row>

    <v-row>
      <v-col lg="2" md="3" sm="4" cols="1">
        <v-text-field readonly :model-value="account.data?.email" label="Email" />
      </v-col>

      <v-col lg="2" md="3" sm="4" cols="1">
        <v-text-field readonly :model-value="account.data?.company" label="Company" />
      </v-col>

      <v-col lg="1" md="2" sm="3" cols="4">
        <v-text-field
          readonly
          :model-value="
            account.data?.phone_new?.phone_cc
              ? `${account.data?.phone_new?.phone_cc} ${account.data?.phone_new?.phone_number}`
              : account.data?.phone || ''
          "
          label="Phone"
        />
      </v-col>

      <v-col lg="1" md="2" sm="3" cols="4">
        <v-text-field
          readonly
          :model-value="formatSecondsToDate(account.data?.date_create || 0)"
          label="Date of create"
        />
      </v-col>

      <v-col lg="1" md="2" sm="3" cols="4">
        <v-text-field readonly :model-value="account.data?.country" label="Country" />
      </v-col>

      <v-col lg="1" md="2" sm="3" cols="4">
        <v-text-field readonly :model-value="account.data?.city" label="City" />
      </v-col>

      <v-col lg="2" md="3" sm="4" cols="1">
        <v-text-field readonly :model-value="account.data?.address" label="Address" />
      </v-col>

      <v-col lg="1" md="2" sm="3" cols="4">
        <v-text-field
          class="whmcs-field"
          readonly
          :model-value="account.data?.whmcs_id"
          label="WHMCS id"
        >
          <template v-slot:append-inner>
            <whmcs-btn :account="account" />
          </template>
        </v-text-field>
      </v-col>
    </v-row>

    <div class="d-flex align-center">
      <v-card-title class="px-0 instances-panel">Instances:</v-card-title>
      <v-switch
        class="ml-3 mt-5"
        density="compact"
        label="Show deleted"
        v-model="showDeletedInstances"
      />
    </div>
    <instances-table
      table-name="account-instances-table"
      no-search
      :show-select="false"
      :custom-filter="{
        account: [uuid],
        status: showDeletedInstances ? [] : notDeletedStatuses,
      }"
    />

    <v-card-title class="px-0">SSH keys:</v-card-title>

    <div class="pt-4">
      <v-menu
        location="bottom"
        transition="slide-y-transition"
        v-model="isVisible"
        :close-on-content-click="false"
      >
        <template v-slot:activator="{ props }">
          <v-btn class="mr-2" v-bind="props"> Create </v-btn>
        </template>
        <v-card class="pa-4">
          <v-row>
            <v-col>
              <v-text-field
                density="compact"
                label="title"
                v-model="newKey.title"
                :rules="generalRule"
              />
            </v-col>
          </v-row>
          <v-row>
            <v-col>
              <v-textarea
                density="compact"
                label="key"
                v-model="newKey.value"
                :rules="generalRule"
              />
            </v-col>
          </v-row>
          <v-row>
            <v-col>
              <v-btn @click="addKey"> Send </v-btn>
            </v-col>
          </v-row>
        </v-card>
      </v-menu>

      <v-btn class="mr-8" :disabled="selected.length < 1" @click="deleteKeys">
        Delete
      </v-btn>
    </div>

    <nocloud-table
      table-name="account-info"
      item-key="value"
      v-model="selected"
      :items="keys"
      :headers="headers"
    />

    <v-btn class="mt-4 mr-2" :loading="isEditLoading" @click="editAccount">
      Save
    </v-btn>
  </v-card>
</template>

<script setup>
import api from "@/api.js";
import nocloudTable from "@/components/table.vue";
import InstancesTable from "@/components/instancesTable.vue";
import ConfirmDialog from "@/components/confirmDialog.vue";
import LoginInAccountIcon from "@/components/ui/loginInAccountIcon.vue";
import hintBtn from "@/components/ui/hintBtn.vue";
import { formatSecondsToDate, notDeletedStatuses } from "@/functions";
import whmcsBtn from "@/components/ui/whmcsBtn.vue";
import { computed, onMounted, onUnmounted, ref, toRefs, watch } from "vue";
import { useStore } from "@/store";
import { useRouter } from "vue-router";
import AdminNotesPinned from "@/components/adminNotesPinned.vue";
import AccountGrade from "@/components/ui/accountGrade.vue";
import useEntityMap from "@/hooks/useEntityMap";

const props = defineProps(["account"]);
const { account } = toRefs(props);

const store = useStore();
const router = useRouter();

// the main account of a subaccount, to name it in the card
const { map: owners, load: loadOwners } = useEntityMap("accounts");
watch(
  () => account.value.accountOwner,
  (owner) => owner && loadOwners([owner]),
  { immediate: true },
);

const newKey = ref({ title: "", value: "" });
const headers = ref([
  { text: "Title", value: "title" },
  { text: "Key", value: "value" },
]);

const generalRule = ref([(v) => !!v || "Required field"]);
const uuid = ref("");
const currency = ref("");
const title = ref("");
const taxRate = ref(0);
const keys = ref([]);
const selected = ref([]);
const isVisible = ref(false);
const isEditLoading = ref(false);
const showDeletedInstances = ref(false);
const statusChangeValue = ref("");
const viewport = ref(window.innerWidth);
const accountGroup = ref(null);
const gradeOverride = ref(null);
const phoneVerified = ref(!!account.value.isPhoneVerified);

const onPhoneVerifiedChange = async (val) => {
  try {
    await api.post("/accounts/check_verify_phone", {
      account: account.value.uuid,
      flag: val,
    });
    account.value.isPhoneVerified = !!val;
    store.commit("snackbar/showSnackbarSuccess", {
      message: "Phone verification changed successfully",
    });
  } catch (e) {
    store.commit("snackbar/showSnackbarError", {
      message: e,
    });
    phoneVerified.value = !!account.value.isPhoneVerified;
  }
};

onMounted(() => {
  title.value = account.value.title;
  currency.value = account.value.currency;
  uuid.value = account.value.uuid;
  accountGroup.value = account.value.accountGroup;
  gradeOverride.value = account.value.gradeOverride || null;
  keys.value = account.value.data?.ssh_keys || [];
  store.dispatch("accountGroups/ensure");

  window.addEventListener("resize", setViewport);

  initTaxRate();
});

onUnmounted(() => {
  window.removeEventListener("resize", setViewport);
});

const currencies = computed(() =>
  store.getters["currencies/all"].filter((c) => c.title !== "NCU")
);
const accountGroups = computed(() => store.getters["accountGroups/all"]);
const gradeItems = computed(() =>
  store.getters["settings/accountGrades"].map((g) => g.title),
);

const isCurrencyReadonly = computed(
  () => account.value.currency && account.value.currency.code !== "NCU"
);
const isLocked = computed(() => account.value.status !== "ACTIVE");
const stateButtons = computed(() => {
  const status = account.value.status?.toLowerCase();
  const lock = {
    hint: "Delete user",
    icon: "mdi-delete",
    newStatusValue: "PERMANENT_LOCK",
    method: permanentLock,
  };

  switch (status) {
    case "lock": {
      return [
        {
          hint: "Unlock access",
          newStatusValue: "ACTIVE",
          icon: "md-lock-off",
        },
        lock,
      ];
    }
    case "active": {
      return [
        { hint: "Block access", icon: "mdi-lock", newStatusValue: "LOCK" },
        lock,
      ];
    }
    default: {
      return [];
    }
  }
});

const whmcsApi = computed(() => store.getters["settings/whmcsApi"]);

const addKey = () => {
  keys.value.push(newKey.value);
  isVisible.value = false;
  newKey.value = { title: "", value: "" };
};
const deleteKeys = () => {
  if (selected.value.length < 1) return;
  const arr = selected.value.map((el) => el.value);

  keys.value = keys.value.filter((el) => !arr.includes(el.value));
  selected.value = [];
};
const updateAccount = (newAccount) => {
  return api.accounts.update(account.value.uuid, newAccount).catch((err) => {
    store.commit("snackbar/showSnackbarError", {
      message: err,
    });
  });
};

const updateAccountGroup = () => {
  const newGroup = accountGroup.value ?? "";
  const currentGroup = account.value.accountGroup ?? "";
  if (newGroup !== currentGroup) {
    return api.post("/accounts/change_account_group", {
      target_account: account.value.uuid,
      account_group: newGroup,
    });
  }
};
const editAccount = async () => {
  const newAccount = {
    ...account.value,
    title: title.value,
    currency: currency.value,
    gradeOverride: gradeOverride.value || "",
    data: {
      ...(account.value.data || {}),
      tax_rate: taxRate.value / 100,
    },
  };
  if (!newAccount.data) {
    newAccount.data = {};
  }
  newAccount.data.ssh_keys = keys.value;

  isEditLoading.value = true;
  try {
    const promises = [
      updateAccount(newAccount).then((res) => {
        if (res) account.value["gradeOverride"] = newAccount.gradeOverride;
      }),
      updateAccountGroup(),
    ];

    await promises;

    store.commit("snackbar/showSnackbarSuccess", {
      message: "Account edited successfully",
    });
  } finally {
    isEditLoading.value = false;
  }
};
const changeStatus = async (newStatus) => {
  statusChangeValue.value = newStatus;
  try {
    await fetch(
      /https:\/\/(.+?\.?\/)/.exec(whmcsApi.value)[0] +
        `modules/addons/nocloud/api/index.php?run=status_user&account=${
          account.value.uuid
        }&status=${newStatus === "ACTIVE" ? "open" : "close"}`
    );
    await updateAccount({ ...account.value, status: newStatus });
    account.value.status = newStatus;
    store.commit("snackbar/showSnackbarSuccess", {
      message: "Status change successfully",
    });
  } finally {
    statusChangeValue.value = "";
  }
};
//need remake to instances api
const permanentLock = async () => {
  const newStatus = "PERMANENT_LOCK";
  statusChangeValue.value = newStatus;
  try {
    const { pool: accountServices = [] } = await api.post("services", {
      filters: { account: account.value.uuid },
    });

    const servicesForDown = accountServices.filter((s) => s.status !== "INIT");
    await Promise.all(servicesForDown.map((s) => api.services.down(s.uuid)));
    await Promise.all(accountServices.map((s) => api.services.delete(s.uuid)));
    await changeStatus(newStatus);
  } catch {
    store.commit("snackbar/showSnackbarError", {
      message: "Error while change status",
    });
  } finally {
    statusChangeValue.value = "";
  }
};

const openInvoice = async () => {
  router.push({
    name: "Invoice create",
    query: { account: account.value.uuid },
  });
};
const setViewport = () => {
  viewport.value = window.innerWidth;
};
const initTaxRate = () => {
  taxRate.value = account.value.data?.tax_rate
    ? account.value.data?.tax_rate * 100
    : 0;
};

watch(account, () => {
  initTaxRate();
  phoneVerified.value = !!account.value.isPhoneVerified;
});
</script>

<script>
export default {
  name: "account-info",
};
</script>

<style scoped lang="scss">
/* the 36px WHMCS button is taller than the input line: center it in the
   field instead of aligning it with the text (it went below the underline) */
.whmcs-field :deep(.v-field__append-inner) {
  padding-top: 0;
  align-items: center;
}

.page__title {
  color: rgb(var(--v-theme-primary));
  font-weight: 400;
  font-size: 32px;
  font-family: "Quicksand", sans-serif;
  line-height: 1em;
  margin-bottom: 10px;
}

.actions {
  position: relative;
  top: -15px;
  right: 40px;
  z-index: 0;

  @media (max-width: 600px) {
    right: auto;
  }
}

.account-additional {
  @media (max-width: 1600px) {
    margin-top: 50px;
  }
  @media (max-width: 1250px) {
    margin-top: 0;
  }
}

.box-color {
  width: 12px;
  height: 12px;
  border-radius: 2px;
  display: inline-block;
  margin-right: 6px;
}
</style>
