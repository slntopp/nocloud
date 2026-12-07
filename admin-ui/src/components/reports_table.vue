<template>
  <v-card elevation="0" color="background-light" class="pa-4">
    <v-row v-if="showDates">
      <div style="max-width: 300px" class="mx-3">
        <date-picker
          label="from"
          :model-value="duration.from"
          @update:model-value="emit('input:duration', { ...duration, from: $event })"
        />
      </div>
      <div style="max-width: 300px" class="mx-3">
        <date-picker
          label="to"
          :model-value="duration.to"
          @update:model-value="emit('input:duration', { ...duration, to: $event })"
        />
      </div>
    </v-row>
    <nocloud-table
      :table-name="tableName"
      @update:model-value="selectRecord"
      :headers="reportsHeaders"
      :items="reports"
      :loading="isLoading"
      :footer-error="fetchError"
      :server-items-length="count"
      :server-side-page="page"
      sort-by="exec"
      sort-desc
      @update:options="setOptions"
      no-hide-uuid
    >
      <template v-slot:[`item.totalPreview`]="{ item }">
        <v-chip>{{
          `${formatPrice(item.total || 0, item.currency)} ${
            item.currency?.code
          }`
        }}</v-chip>
      </template>
      <template v-slot:[`item.totalDefaultPreview`]="{ item }">
        <v-chip
          >{{
            `${formatPrice(item.totalDefault || 0, item.currency)} ${
              defaultCurrency?.code
            }`
          }}
        </v-chip>
      </template>

      <template v-slot:[`item.meta`]="{ item }">
        <v-chip
          class="mr-1"
          size="small"
          v-for="{ key, value } in getItemMeta(item)"
          :key="key"
        >
          {{ value }}
        </v-chip>
      </template>

      <template v-slot:[`item.exec`]="{ value }">
        <span>{{ formatSecondsToDate(value, true) }}</span>
      </template>
      <template v-slot:[`item.meta.payment_date`]="{ value }">
        <div class="d-flex justify-center align-center">
          {{ value ? formatSecondsToDate(value, true) : "-" }}
        </div>
      </template>
      <template v-slot:[`item.status`]="{ item }">
        <div class="d-flex justify-center">
          <v-chip variant="flat" :color="getStatusColor(item)">
            {{ getStatus(item) }}
          </v-chip>
        </div>
      </template>
      <template v-slot:[`item.instance`]="{ value }">
        <span v-if="!value">-</span>
        <router-link
          v-else-if="!isInstancesLoading"
          :to="{ name: 'Instance', params: { instanceId: value } }"
        >
          {{ getShortName(getInstance(value)?.title || value) }}
        </router-link>

        <v-skeleton-loader type="text" v-else />
      </template>
      <template v-slot:[`item.meta.transactionType`]="{ item }">
        <span>{{ getReportType(item) }}</span>
      </template>
      <template v-slot:[`item.actions`]="{ item }">
        <div class="d-flex justify-start align-center">
          <v-btn
            v-for="action in getReportActions(item)"
            :key="action.title"
            @click="callAction(item, action.action)"
            size="small"
            :disabled="
              !!runningActionName &&
              (runningActionName !== action.action ||
                runningActionReportUuid !== item.uuid)
            "
            :loading="
              !!runningActionName &&
              runningActionName === action.action &&
              runningActionReportUuid === item.uuid
            "
            class="mx-1"
            :icon="!!action.icon" variant="text"
          >
            <span v-if="!action.icon">
              {{ action.title }}
            </span>
            <v-icon v-else>{{ action.icon }}</v-icon>
          </v-btn>
        </div>
      </template>
      <template v-slot:[`item.account`]="{ value }">
        <span v-if="!value">-</span>
        <template v-else-if="!isAccountsLoading">
          <router-link :to="{ name: 'Account', params: { accountId: value } }">
            {{ getShortName(getAccount(value)?.title || value) }}
          </router-link>
          <account-grade :account="getAccount(value)" />
        </template>
        <v-skeleton-loader type="text" v-else />
      </template>
    </nocloud-table>
  </v-card>
</template>

<script setup>
import useEntityMap from "@/hooks/useEntityMap";
import { toRefs, ref, computed, watch } from "vue";
import api from "@/api";
import NocloudTable from "@/components/table.vue";
import { useStore } from "@/store";
import DatePicker from "@/components/ui/datePicker.vue";
import useCurrency from "@/hooks/useCurrency";
import { debounce, formatSecondsToDate, getShortName } from "@/functions";
import { useRouter } from "vue-router";
import { formatPrice } from "../functions";
import AccountGrade from "@/components/ui/accountGrade.vue";

const props = defineProps({
  filters: { type: Object },
  hideInstance: { type: Boolean, default: false },
  hideAccount: { type: Boolean, default: false },
  selectRecord: { type: Function, default: () => {} },
  tableName: { type: String },
  showDates: { type: Boolean, default: false },
  duration: { type: Object, default: () => ({ from: null, to: null }) },
});
const { filters, hideInstance, hideAccount, duration, showDates } =
  toRefs(props);

const emit = defineEmits(["input:unique", "input:duration"]);

const store = useStore();
const router = useRouter();
const { rates, convertFrom, defaultCurrency } = useCurrency();

const reports = ref([]);
const count = ref(10);
const page = ref(1);
const isFetchLoading = ref(false);
const isCountLoading = ref(false);
const runningActionName = ref("");
const runningActionReportUuid = ref("");
const fetchError = ref("");
const options = ref({});
const {
  map: accounts,
  isLoading: isAccountsLoading,
  load: loadAccounts,
} = useEntityMap("accounts");
const {
  map: instances,
  isLoading: isInstancesLoading,
  load: loadInstances,
} = useEntityMap("instances");

const reportsHeaders = computed(() => {
  const headers = [
    { text: "Duration", value: "duration", sortable: false },
    { text: "Executed date", value: "exec" },
    { text: "Payment date", value: "meta.payment_date" },
    { text: "Status", value: "status", sortable: false },
    { text: "Total", value: "totalPreview" },
    {
      text: "Total in default currency",
      value: "totalDefaultPreview",
      sortable: false,
    },
    { text: "Product or resource", value: "item", sortable: false },
    { text: "Meta", value: "meta", sortable: false },
    { text: "Type", value: "meta.transactionType" },
    { text: "Actions", value: "actions", sortable: false },
  ];

  if (!hideAccount.value) {
    headers.push({ text: "Account", value: "account" });
  }
  if (!hideInstance.value) {
    headers.push({ text: "Instance", value: "instance" });
  }

  return headers;
});

const isLoading = computed(() => {
  return isFetchLoading.value || isCountLoading.value;
});

const requestOptions = computed(() => ({
  filters: filters.value,
  page: page.value,
  limit: options.value.itemsPerPage,
  field: options.value.sortBy[0],
  sort: options.value.sortBy[0] && options.value.sortDesc[0] ? "DESC" : "ASC",
}));

const whmcsApi = computed(() => store.getters["settings/whmcsApi"]);
const transactionTypes = computed(() => store.getters["transactions/types"]);

const getReportActions = (report) => {
  const actions = [];
  const status = getStatus(report);
  switch (status) {
    case "Paid": {
      if (report.meta.transactionType?.startsWith("invoice")) {
        actions.push({
          icon: "mdi-alpha-w-box",
          action: "invoice",
          handler: downloadInvoice,
        });
      }
      break;
    }
    case "Unpaid": {
      if (report.meta.transactionType?.startsWith("invoice")) {
        actions.push({
          icon: "mdi-alpha-w-box",
          action: "invoice",
          handler: downloadInvoice,
        });
        actions.push({ title: "Email", action: "email", handler: sendEmail });
      }
      break;
    }
  }

  if (report.meta.transactionType?.startsWith("invoice")) {
    actions.push({
      title: "Open",
      action: "open",
      handler: openInvoice,
    });
  }

  return actions;
};

/**
 * How the AI driver billed a request, from what it writes:
 * - instance: made with an AI instance's token, a record on the instance with resource
 *   AI-Provider-Fee (and transactionType system, as instance billing sets it);
 * - key: made with an account's API key, meta.reason "AI provider usage" and meta.key;
 * - account: made signed in as the account (a chat), meta.reason "AI provider usage", no key;
 * - package: paid from an AI package, meta.reason "AI package credit" and meta.credit.
 */
const AI_RESOURCE = "AI-Provider-Fee";
const AI_CHANNEL_TITLES = {
  instance: "AI usage (instance token)",
  key: "AI usage (API key)",
  account: "AI usage (account)",
  package: "AI package credit",
};

const getAiChannel = (record) => {
  const { reason, key } = record.meta || {};
  if (reason === "AI package credit") {
    return "package";
  }
  if (reason === "AI provider usage") {
    return key ? "key" : "account";
  }
  return record.resource === AI_RESOURCE ? "instance" : null;
};

const getRecordItem = (record) => {
  const item = record.product || record.resource;
  const channel = getAiChannel(record);
  if (channel) {
    const name = item || (channel === "package" ? "AI package" : AI_RESOURCE);
    const model = record.meta?.model;
    return model ? `${name} (${model})` : name;
  }
  return item || record.meta?.description || "";
};

const getTypeTitle = (key) =>
  transactionTypes.value.find((t) => t.key === key)?.title;

const getReportType = (item) => {
  const channel = getAiChannel(item);
  if (channel) {
    return AI_CHANNEL_TITLES[channel];
  }

  const { transactionType: type } = item.meta;

  if (type) {
    return getTypeTitle(type) || type.charAt(0).toUpperCase() + type.slice(1);
  }

  // a transaction created without a type: a negative cost tops the balance up
  if (item.total > 0) {
    return getTypeTitle("transaction top-up");
  }
  if (item.total < 0) {
    return getTypeTitle("transaction payment");
  }
  return "Unknown";
};

const fetchReports = async () => {
  init();
  isFetchLoading.value = true;
  fetchError.value = "";
  try {
    const { records: result } = await api.reports.list(requestOptions.value);
    reports.value = result.map((r) => {
      const credit = packageCredit(r);
      if (credit !== null) {
        r = { ...r, cost: credit, currency: defaultCurrency.value };
      }

      return {
        total: -r.cost,
        start: r.start,
        end: r.end,
        duration: `${formatSecondsToDate(
          r.start,
          true
        )} - ${formatSecondsToDate(r.end, true)}`,
        exec: r.exec,
        transactionUuid: r.meta?.transaction,
        currency: r.currency,
        item: getRecordItem(r),
        product: r.product,
        resource: r.resource,
        uuid: r.uuid,
        instance: r.instance,
        account: r.account,
        meta: {
          ...r.meta,
        },
        totalDefault: -convertFrom(r.cost, r.currency),
      };
    });
  } catch (e) {
    fetchError.value = e.message;
  } finally {
    isFetchLoading.value = false;
  }
};

const fetchReportsDebounced = debounce(fetchReports);

/**
 * What a request paid from an AI package took from its credit, in the default currency: the driver
 * records it with a zero cost, as nothing leaves the balance, and the amount in meta.credit.
 */
const packageCredit = (record) =>
  record.meta?.reason === "AI package credit"
    ? +record.meta.credit || 0
    : null;

const setOptions = (newOptions) => {
  const sortByReplaceKeys = {
    totalPreview: "total",
    totalDefaultPreview: "total",
    duration: "start",
  };
  newOptions = {
    ...newOptions,
    sortBy: newOptions.sortBy.map((k) => sortByReplaceKeys[k] || k),
  };
  page.value = newOptions.page;
  if (JSON.stringify(newOptions) !== JSON.stringify(options.value)) {
    options.value = newOptions;
  }
};

const init = async () => {
  isCountLoading.value = true;
  try {
    const { total, unique } = await api.reports.count(requestOptions.value);
    count.value = +total;
    emit("input:unique", unique);
  } finally {
    isCountLoading.value = false;
  }
};

const getAccount = (value) => accounts.value[value];
const getInstance = (value) => instances.value[value];

const getStatus = (item) => {
  if (item.meta?.status) {
    return item.meta?.status;
  }
  return item.meta?.payment_date ? "Paid" : "Unpaid";
};

const getStatusColor = (item) => {
  return {
    Paid: "success",
    Unpaid: "error",
    Terminate: "blue-grey-darken-2",
    Draft: "blue",
    Cancelled: "warning",
  }[getStatus(item)];
};

const getItemMeta = (item) => {
  const meta = JSON.parse(JSON.stringify(item.meta));

  const ignoredKeys = [
    "transaction",
    "payment_date",
    "transactionType",
    "no_discount_price",
    "type",
    // shown in the type and product columns, or as the instance
    "reason",
    "model",
    "instance_uuid",
  ];

  ignoredKeys.forEach((key) => delete meta[key]);

  if (getAiChannel(item)) {
    // the AI driver's own name, the same on all its records
    delete meta.service;
    // who made the request: worth a chip only when a sub-account spent on its owner
    if (meta.user === item.account) {
      delete meta.user;
    }
  }

  const labels = {
    key: () => `API key ${meta.key}`,
    agent: () => `agent ${meta.agent}`,
    user: () =>
      `by ${getShortName(getAccount(meta.user)?.title || meta.user)}`,
  };

  return Object.keys(meta)
    .filter((key) => meta[key] !== "" && meta[key] !== null && meta[key] !== undefined)
    .map((key) => ({
      key: key,
      value: labels[key]
        ? labels[key]()
        : typeof meta[key] === "object"
        ? JSON.stringify(meta[key])
        : meta[key],
    }));
};

const callAction = async (report, action) => {
  runningActionName.value = action;
  runningActionReportUuid.value = report.uuid;
  try {
    const actions = getReportActions(report);
    await actions.find((a) => a.action === action).handler(report);
  } finally {
    runningActionName.value = "";
    runningActionReportUuid.value = "";
  }
};

const sendEmail = async (report) => {
  try {
    await fetch(
      /https:\/\/(.+?\.?\/)/.exec(whmcsApi.value)[0] +
        `modules/addons/nocloud/api/index.php?run=send_email&account=${report.account}&invoiceid=${report.transactionUuid}`
    );
    store.commit("snackbar/showSnackbarSuccess", {
      message: "Email resend successfully",
    });
  } catch {
    store.commit("snackbar/showSnackbarError", {
      message: "Error while try resend email",
    });
  }
};

const downloadInvoice = async (report) => {
  try {
    const response = await fetch(
      /https:\/\/(.+?\.?\/)/.exec(whmcsApi.value)[0] +
        `modules/addons/nocloud/api/index.php?run=download_invoice&account=${report.account}&invoiceid=${report.transactionUuid}`
    );
    const data = await response.json();
    window.open(data, "_blanc");
  } catch {
    store.commit("snackbar/showSnackbarError", {
      message: "Error while download invoice",
    });
  }
};

const openInvoice = (report) => {
  router.push({
    name: "Transaction edit",
    params: { uuid: report.meta.transaction },
  });
};

watch(rates, () => {
  reports.value = reports.value.map((r) => ({
    ...r,
    totalDefault: convertFrom(r.total, r.currency),
  }));
});

watch(filters, fetchReportsDebounced, { deep: true });
watch(options, fetchReportsDebounced);

watch(reports, () => {
  loadAccounts([
    ...reports.value.map(({ account }) => account),
    // sub-accounts that spent on AI as their owner
    ...reports.value.map(({ meta }) => meta?.user).filter(Boolean),
  ]);

  loadInstances(reports.value.map(({ instance }) => instance));
});
</script>
