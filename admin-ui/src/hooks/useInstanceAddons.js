import { ref, watch } from "vue";
import { useStore } from "@/store";

const useInstanceAddons = (instance, setValue) => {
  const store = useStore();

  const tarrifAddons = ref([]);
  const fetchedAddons = ref({});
  const isAddonsLoading = ref(false);

  const setTariffAddons = () => {
    const addons = [];
    const plan = instance.value.billing_plan;
    if (plan) {
      (plan.addons || []).filter(Boolean).forEach((key) => addons.push(key));
      if (instance.value.product && plan.products?.[instance.value.product]) {
        (plan.products[instance.value.product].addons || [])
          .filter(Boolean)
          .forEach((key) => addons.push(key));
      }
    }
    tarrifAddons.value = addons;
  };

  watch(tarrifAddons, (value) => {
    const pending = value.filter((uuid) => !fetchedAddons.value[uuid]);
    if (pending.length > 0) {
      isAddonsLoading.value = true;
      pending.forEach(async (uuid) => {
        try {
          fetchedAddons.value[uuid] = store.getters["addons/addonsClient"].get({
            uuid,
          });
          fetchedAddons.value[uuid] = (await fetchedAddons.value[uuid]).toJson();
        } catch {
          fetchedAddons.value[uuid] = undefined;
        } finally {
          setTimeout(() => {
            isAddonsLoading.value = Object.values(fetchedAddons.value).some(
              (acc) => acc instanceof Promise
            );
          }, 0);
        }
      });
    } else {
      isAddonsLoading.value = Object.values(fetchedAddons.value).some(
        (acc) => acc instanceof Promise
      );
    }

    setValue(
      "addons",
      (instance.value.addons || []).filter((addon) =>
        tarrifAddons.value.includes(addon)
      )
    );
  });

  const getAvailableAddons = () => {
    return tarrifAddons.value
      .map((uuid) => fetchedAddons.value[uuid])
      .filter((addon) => addon && !(addon instanceof Promise));
  };

  return {
    tarrifAddons,
    setTariffAddons,
    getAvailableAddons,
    isAddonsLoading,
  };
};

export default useInstanceAddons;
